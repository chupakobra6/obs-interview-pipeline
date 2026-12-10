package sobestech

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
	"github.com/chupakobra6/obs-interview-pipeline/internal/processor"
	jobqueue "github.com/chupakobra6/obs-interview-pipeline/internal/queue"
)

type testTranscriber struct{ err error }

func (s testTranscriber) Transcribe(context.Context, string, string) (asr.Result, error) {
	return asr.Result{
		ContractVersion: 4, ProfileID: "adaptive-media-v2", ValidationStatus: "transcribed",
		Text: "Синтетическое интервью.", SpeechDetected: true,
		Backend:     []byte(`{"language":"ru"}`),
		Diagnostics: []byte(`{"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":21,"latin_letters":0,"other_letters":0}}`),
	}, s.err
}

func TestSobesTechApprovedCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("uses disposable MP4 with FFmpeg")
	}
	dir := t.TempDir()
	cfg := importerTestConfig(dir)
	if output, err := exec.Command(cfg.FFmpegCommand, "-hide_banner", "-encoders").CombinedOutput(); err != nil || !strings.Contains(string(output), "libx265") {
		t.Skip("FFmpeg with libx265 is unavailable")
	}
	fixture := filepath.Join(dir, "fixture.mp4")
	args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=24:d=2",
		"-f", "lavfi", "-i", "sine=f=440:r=48000:d=2", "-c:v", "libx265", "-threads", "2", "-x265-params", "pools=1:log-level=error",
		"-c:a", "aac", "-b:a", "160k", "-movflags", "+faststart", fixture}
	if data, err := exec.CommandContext(t.Context(), cfg.FFmpegCommand, args...).CombinedOutput(); err != nil {
		t.Fatalf("make synthetic MP4: %v: %s", err, data)
	}
	fixtureBytes, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	// A valid free box makes the size limit independent of encoder variance.
	freeBox := make([]byte, 65536)
	copy(freeBox, "\x00\x01\x00\x00free")
	fixtureBytes = append(fixtureBytes, freeBox...)

	for _, mode := range []string{"remove", "keep", "decline", "asr-error", "changed-mp4", "changed-json", "restore+retry", "video-decode-error", "legacy-done", "changed-language"} {
		t.Run(mode, func(t *testing.T) {
			cfg := importerTestConfig(t.TempDir())
			cfg.OutputWidth, cfg.OutputHeight, cfg.OutputFPS = 320, 240, 24
			cfg.SobesTechSettleSeconds = 0
			source, manifest := writeCompletedRecording(t, cfg, "Interview_2026-09-07_14-00-00.001", "completed")
			write := func(path string, data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(source, fixtureBytes)
			if err := writeJSONAtomic(manifest, sourceManifest{
				ID: "synthetic", Status: "completed", Path: source, ManifestPath: manifest, SizeBytes: int64(len(fixtureBytes)),
			}); err != nil {
				t.Fatal(err)
			}
			sidecar := strings.TrimSuffix(source, ".mp4") + ".wav"
			write(sidecar, []byte("unrelated sidecar"))
			importer := New(cfg)
			var staging, id string
			importer.Prompt = func(path, token string) error {
				if id != "" {
					t.Fatal("duplicate prompt")
				}
				staging, id = path, token
				return nil
			}
			checkImport := func(wantErr string) Report {
				t.Helper()
				report, err := importer.Import(t.Context())
				if (err != nil) != (wantErr != "") || (err != nil && !strings.Contains(err.Error(), wantErr)) {
					t.Fatalf("import = %+v, %v, want error %q", report, err, wantErr)
				}
				return report
			}
			if report := checkImport(""); report.Prompted != 1 {
				t.Fatalf("initial import = %+v", report)
			}
			assertExists := func(path string, want bool) {
				t.Helper()
				_, err := os.Stat(path)
				if (want && err != nil) || (!want && !errors.Is(err, os.ErrNotExist)) {
					t.Fatalf("path %s existence: got %v, want present=%t", path, err, want)
				}
			}
			if mode == "decline" {
				if err := os.Remove(staging); err != nil {
					t.Fatal(err)
				}
				checkImport("")
				assertExists(source, true)
				return
			}
			options := policy.Options{AudioMode: policy.AudioPreserve, DeleteSource: mode != "keep"}
			var job jobqueue.Job
			if mode == "legacy-done" {
				job, err = jobqueue.Enqueue(cfg, staging, options)
			} else {
				job, err = Enqueue(cfg, id, staging, options)
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode != "legacy-done" {
				replay, err := Enqueue(cfg, id, staging, options)
				if err != nil || replay.ID != job.ID {
					t.Fatalf("retry enqueue = %s, %v, want %s", replay.ID, err, job.ID)
				}
			}
			checkImport("")
			assertExists(source, true) // Queued is not done.
			assertExists(staging, true)
			pipeline := processor.New(cfg)
			if mode == "asr-error" {
				pipeline.Transcriber = testTranscriber{err: errors.New("fixture ASR failed")}
			} else {
				pipeline.Transcriber = testTranscriber{}
			}
			result, processErr := pipeline.ProcessWithSource(t.Context(), job.Path, job.Options, job.Source)
			if (processErr != nil) != (mode == "asr-error") {
				t.Fatalf("process = %+v, %v", result, processErr)
			}
			if processErr == nil {
				job.Output = &jobqueue.Output{FinalDir: result.FinalDir, VideoPath: result.VideoPath, TranscriptPath: result.TranscriptPath, ManifestPath: result.ManifestPath}
			}
			queued := filepath.Join(cfg.QueueDir(), job.ID+".json")
			if err := jobqueue.Finish(cfg, queued, job, processErr); err != nil {
				t.Fatal(err)
			}
			if mode == "asr-error" {
				checkImport("")
				assertExists(source, true)
				assertExists(staging, true)
				return
			}
			assertExists(staging, false)
			for _, path := range []string{result.VideoPath, result.TranscriptPath, result.ManifestPath} {
				assertExists(path, true)
			}
			if mode != "legacy-done" {
				replay, err := Enqueue(cfg, id, staging, options)
				if err != nil || replay.ID != job.ID {
					t.Fatalf("retry after worker removed staging = %+v, %v", replay, err)
				}
			}

			switch mode {
			case "changed-language":
				importer.Config.TranscriptionLanguage = "en"
				checkImport("published ASR language")
				assertExists(source, true)
			case "changed-mp4":
				info, err := os.Stat(source)
				if err != nil {
					t.Fatal(err)
				}
				changed := append([]byte(nil), fixtureBytes...)
				changed[len(changed)-1] = 'x'
				write(source, changed)
				if err := os.Chtimes(source, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				checkImport("recording content changed")
			case "changed-json":
				content, err := os.ReadFile(manifest)
				if err != nil {
					t.Fatal(err)
				}
				write(manifest, append(content, ' '))
				checkImport("completed job no longer matches")
			case "restore+retry":
				saved, ok := readReceipt(filepath.Join(cfg.SobesTechReceiptsDir(), id+".json"))
				if !ok {
					t.Fatal("receipt missing")
				}
				saved.Status = "cleanup-verified"
				if err := writeJSONAtomic(importer.cleanupReceiptPath(manifest), saved); err != nil {
					t.Fatal(err)
				}
				holding := filepath.Join(filepath.Dir(source), importer.holdingDir(manifest))
				if err := os.Mkdir(holding, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(source, filepath.Join(holding, "original")); err != nil {
					t.Fatal(err)
				}
				transcript, err := os.ReadFile(result.TranscriptPath)
				if err != nil {
					t.Fatal(err)
				}
				write(result.TranscriptPath, []byte("broken but nonempty"))
				checkImport("transcript differs")
				assertExists(source, true)
				assertExists(holding, false)
				write(result.TranscriptPath, transcript)
				checkImport("")
			case "video-decode-error":
				brokenFFmpeg := filepath.Join(t.TempDir(), "ffmpeg")
				if err := os.WriteFile(brokenFFmpeg, []byte("#!/bin/sh\nprintf 'frame=4\\nout_time_us=160000\\nprogress=end\\n'\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				importer.Config.FFmpegCommand = brokenFFmpeg
				checkImport("decoded video ended")
				assertExists(source, true)
				importer.Config.FFmpegCommand = cfg.FFmpegCommand
				checkImport("")
			case "remove":
				// A temporary done+queued overlap happens during Finish (or
				// after a crash before it unlinks the queued receipt).
				if err := writeJSONAtomic(queued, job); err != nil {
					t.Fatal(err)
				}
				checkImport("")
				assertExists(source, true)
				if removed, err := jobqueue.RemoveFinishedPending(cfg, queued); err != nil || !removed {
					t.Fatalf("recover queue handoff = %t, %v", removed, err)
				}
				var group sync.WaitGroup
				for range 2 {
					group.Go(func() {
						if _, err := importer.Import(t.Context()); err != nil {
							t.Error(err)
						}
					})
				}
				group.Wait()
				before := snapshotReceipts(t, cfg)
				checkImport("")
				assertUnchangedReceipts(t, cfg, before)
			default:
				checkImport("")
			}
			assertExists(source, mode != "remove" && mode != "restore+retry" && mode != "video-decode-error")
			assertExists(manifest, true)
			assertExists(sidecar, true)
		})
	}
}
