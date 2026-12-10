package queue

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/media"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
)

func TestQueueLifecycle(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{StateDir: filepath.Join(dir, "state")}
	recording := filepath.Join(dir, "recording.mp4")
	if err := os.WriteFile(recording, []byte("recording"), 0o600); err != nil {
		t.Fatal(err)
	}
	options := policy.Options{DeleteSource: false, AudioMode: policy.AudioPreserve}
	job, err := Enqueue(cfg, recording, options)
	if err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	paths, err := Pending(cfg)
	if err != nil || len(paths) != 1 {
		t.Fatalf("Pending() = %v, %v", paths, err)
	}
	read, err := Read(paths[0])
	if err != nil || read.ID != job.ID || read.Path != recording || read.Options != options {
		t.Fatalf("Read() = %#v, %v", read, err)
	}
	jobErr := errors.New("synthetic failure")
	if err := Finish(cfg, paths[0], job, jobErr); err != nil {
		t.Fatalf("Finish() error = %v", err)
	}
	paths, err = Pending(cfg)
	if err != nil || len(paths) != 0 {
		t.Fatalf("Pending() after finish = %v, %v", paths, err)
	}
	failedPath := filepath.Join(cfg.FailedDir(), job.ID+".json")
	failed, err := Read(failedPath)
	if err != nil || failed.Error != jobErr.Error() {
		t.Fatalf("failed job = %#v, %v", failed, err)
	}
	status, err := Lookup(cfg, job.ID)
	if err != nil || status.Status != "failed" || status.Error != jobErr.Error() || status.Output != nil {
		t.Fatalf("failed status = %#v, %v", status, err)
	}
}

func TestPublishQueuedJobDoesNotOverwrite(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	job := Job{ID: "same-id", Path: "/tmp/original.mp4", Options: policy.Options{AudioMode: policy.AudioPreserve}}
	if err := publishQueuedJob(cfg, job); err != nil {
		t.Fatal(err)
	}
	replacement := job
	replacement.Path = "/tmp/replacement.mp4"
	if err := publishQueuedJob(cfg, replacement); !errors.Is(err, os.ErrExist) {
		t.Fatalf("publish with existing ID: %v", err)
	}
	status, err := Lookup(cfg, job.ID)
	if err != nil || status.Status != "queued" || status.Path != job.Path || status.Options != job.Options {
		t.Fatalf("original job was not preserved: %#v, %v", status, err)
	}
}

func TestLookupLegacyRejectedJob(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	if err := os.MkdirAll(cfg.FailedDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.FailedDir(), "rejected.json"), []byte(`{"id":"rejected","path":"<invalid>","options":{"delete_source":false,"audio_mode":""},"finished_at":"2026-11-09T12:00:00+03:00","error":"decode job: unexpected end of JSON input"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := Lookup(cfg, "rejected")
	if err != nil || status.Status != "failed" || status.Error != "decode job: unexpected end of JSON input" || status.Output != nil {
		t.Fatalf("legacy rejected status = %#v, %v", status, err)
	}
}

func TestLookupValidatesTerminalReceiptsWithoutRewritingHistory(t *testing.T) {
	old := Job{ID: "job", Path: "/tmp/recording.mp4", EnqueuedAt: time.Unix(1, 0), FinishedAt: time.Unix(2, 0)}
	modern := old
	modern.Source = &media.FileIdentity{SizeBytes: 16}
	modern.Options.AudioMode = policy.AudioPreserve
	modern.Output = &Output{FinalDir: "/tmp/result", VideoPath: "recording.mp4", TranscriptPath: "transcript.md", ManifestPath: "manifest.json"}
	frames := modern
	frames.Options = policy.Options{DeleteSource: true, FrameIntervalSeconds: 30}
	frames.Output = &Output{FinalDir: "/tmp/result", TimelinePath: "frames/timeline.json", TranscriptPath: "transcript.md", ManifestPath: "manifest.json"}
	badFrames := frames
	badFrames.Output = modern.Output
	rejected := old
	rejected.Error = "could not process recording"
	for _, row := range []struct {
		name       string
		done       *Job
		failed     *Job
		wantStatus string
		wantError  string
	}{
		{name: "old done without output or options", done: &old, wantStatus: "done"},
		{name: "old failed", failed: &rejected, wantStatus: "failed"},
		{name: "valid done with output", done: &modern, wantStatus: "done"},
		{name: "valid done with timeline", done: &frames, wantStatus: "done"},
		{name: "frames done with video instead of timeline", done: &badFrames, wantError: "no consistent output"},
		{name: "done and failed", done: &modern, failed: &rejected, wantError: "both done and failed"},
		{name: "false success with error", done: &rejected, wantError: "contains an error"},
		{name: "readable but incomplete done", done: &Job{ID: old.ID, Path: old.Path}, wantError: "no completion time"},
		{name: "new done with missing output", done: &Job{
			ID: modern.ID, Path: modern.Path, EnqueuedAt: modern.EnqueuedAt, FinishedAt: modern.FinishedAt,
			Options: modern.Options, Source: modern.Source,
		}, wantError: "no output"},
		{name: "done with incomplete output paths", done: &Job{
			ID: modern.ID, Path: modern.Path, EnqueuedAt: modern.EnqueuedAt, FinishedAt: modern.FinishedAt,
			Options: modern.Options, Source: modern.Source, Output: &Output{FinalDir: "/tmp/result"},
		}, wantError: "no consistent output"},
		{name: "failed without an error", failed: &old, wantError: "no consistent error"},
	} {
		t.Run(row.name, func(t *testing.T) {
			cfg := config.Config{StateDir: t.TempDir()}
			for dir, job := range map[string]*Job{cfg.DoneDir(): row.done, cfg.FailedDir(): row.failed} {
				if job == nil {
					continue
				}
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				prepared, err := stageJSON(dir, job)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(prepared, filepath.Join(dir, job.ID+".json")); err != nil {
					t.Fatal(err)
				}
			}
			status, err := Lookup(cfg, old.ID)
			if row.wantError != "" {
				if !errors.Is(err, errInvalidJob) || !strings.Contains(err.Error(), row.wantError) || status.Status != "" {
					t.Fatalf("Lookup() = %+v, %v, want invalid receipt: %q", status, err, row.wantError)
				}
				return
			}
			if err != nil || status.Status != row.wantStatus {
				t.Fatalf("Lookup() = %+v, %v, want %q", status, err, row.wantStatus)
			}
		})
	}
}

func TestConflictingTerminalDecisionDoesNotConsumePendingJob(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{StateDir: filepath.Join(dir, "state")}
	source := filepath.Join(dir, "source.mp4")
	if err := os.WriteFile(source, []byte("recording"), 0o600); err != nil {
		t.Fatal(err)
	}
	queued, err := Enqueue(cfg, source, policy.Options{AudioMode: policy.AudioPreserve})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.DoneDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	terminal := queued
	terminal.FinishedAt = time.Now()
	terminal.Options.DeleteSource = true
	terminal.Output = &Output{FinalDir: dir, VideoPath: "recording.mp4", TranscriptPath: "transcript.md", ManifestPath: "manifest.json"}
	staged, err := stageJSON(cfg.DoneDir(), terminal)
	if err != nil {
		t.Fatal(err)
	}
	name := queued.ID + ".json"
	if err := os.Rename(staged, filepath.Join(cfg.DoneDir(), name)); err != nil {
		t.Fatal(err)
	}
	if status, err := Lookup(cfg, queued.ID); !errors.Is(err, errInvalidJob) || status.Status != "" {
		t.Fatalf("lookup presented a conflicting decision as complete: %+v, %v", status, err)
	}
	if _, err := RemoveFinishedPending(cfg, filepath.Join(cfg.QueueDir(), name)); !errors.Is(err, ErrReceiptConflict) {
		t.Fatalf("expected a terminal decision conflict: %v", err)
	}
	status, err := Lookup(cfg, queued.ID)
	if err != nil || status.Status != "done" || status.Options != terminal.Options {
		t.Fatalf("status no longer reads the prior receipt unchanged: %+v, %v", status, err)
	}
	paths, err := filepath.Glob(filepath.Join(cfg.StateDir, "queue-conflicts", "*", name))
	if err != nil || len(paths) != 1 {
		t.Fatalf("quarantined queue records: %v, %v", paths, err)
	}
	held, err := Read(paths[0])
	if err != nil || held.ID != queued.ID || held.Options != queued.Options {
		t.Fatalf("pending decision was not preserved: %+v, %v", held, err)
	}
}
