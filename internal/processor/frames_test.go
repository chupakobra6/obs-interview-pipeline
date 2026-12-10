package processor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
)

func TestFramesAndTranscriptPublicationAndRetry(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	for _, test := range []struct {
		name         string
		audio        []string
		wantText     string
		wantError    string
		corruptStage bool
		shortDecode  bool
	}{
		{name: "multitrack", audio: []string{
			"-f", "lavfi", "-i", "sine=f=430:r=48000:d=1",
			"-f", "lavfi", "-i", "sine=f=980:r=48000:d=4",
			"-map", "0:v", "-map", "1:a", "-map", "2:a",
		}, wantText: "Проверка двух дорожек.\n"},
		{name: "video-only", wantText: "_В записи нет аудиодорожек._\n"},
		{name: "silence", audio: []string{
			"-f", "lavfi", "-i", "anullsrc=r=44100:d=4",
			"-f", "lavfi", "-i", "anullsrc=r=48000:d=3",
			"-map", "0:v", "-map", "1:a", "-map", "2:a",
		}, wantText: "_Аудиодорожки содержат только цифровую тишину._\n"},
		{name: "quiet", audio: []string{"-f", "lavfi", "-i", "sine=f=430:r=48000:d=4,volume=0.001", "-map", "0:v", "-map", "1:a"}, wantError: "nonzero samples"},
		{name: "short-native-decode", audio: []string{"-f", "lavfi", "-i", "anullsrc=r=48000:d=4", "-map", "0:v", "-map", "1:a"},
			shortDecode: true, wantError: "could not confirm complete native-channel decode"},
		{name: "damaged-stage", audio: []string{"-f", "lavfi", "-i", "sine=f=430:r=48000:d=4", "-map", "0:v", "-map", "1:a"}, corruptStage: true, wantError: "verify visual context"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			input := filepath.Join(dir, "recording.mov")
			args := []string{"-v", "error", "-f", "lavfi", "-i", "color=c=red:s=128x72:d=4"}
			args = append(args, test.audio...)
			args = append(args, "-c:v", "mpeg4", "-c:a", "pcm_s16le", input)
			if data, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
				t.Fatalf("make recording: %v: %s", err, data)
			}
			cfg := config.Default(t.TempDir())
			cfg.AllowedInputDir, cfg.OutputDir = dir, filepath.Join(dir, "output")
			cfg.FFmpegCommand, cfg.FFprobeCommand = ffmpeg, ffprobe
			if test.shortDecode {
				t.Setenv("OBS_TEST_REAL_FFMPEG", ffmpeg)
				cfg.FFmpegCommand = filepath.Join(dir, "ffmpeg")
				wrapper := `#!/bin/sh
case " $* " in
    *" -f framehash "*) exec "$OBS_TEST_REAL_FFMPEG" -t 2 "$@" ;;
    *) exec "$OBS_TEST_REAL_FFMPEG" "$@" ;;
esac
`
				if err := os.WriteFile(cfg.FFmpegCommand, []byte(wrapper), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			pipeline := New(cfg)
			pipeline.Compressor = nil
			asrCalls := 0
			pipeline.Transcriber = coverageTranscriberFunc(func(_ context.Context, mix, work string) (asr.Result, error) {
				asrCalls++
				if filepath.Base(mix) != "asr.flac" {
					t.Fatalf("ASR did not receive the verified lossless mix: %s", mix)
				}
				if test.corruptStage {
					frame := theOnlyJPEG(t, filepath.Join(filepath.Dir(work), "frames"))
					if err := os.WriteFile(frame, []byte("damaged"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				result := syntheticTranscript("Проверка двух дорожек.")
				result.ValidationStatus = "full-speech-coverage-validated"
				result.Diagnostics = []byte(`{"source_audio_duration_seconds":4,` + russianScriptDiagnostics + "}")
				return result, nil
			})
			refusedTrash := errors.New("simulated Trash failure")
			trashCalls := 0
			output := filepath.Join(cfg.OutputDir, "recording")
			pipeline.Trash = func(_ context.Context, _ string) error {
				trashCalls++
				if _, err := os.Stat(filepath.Join(output, "frames", "timeline.json")); err != nil {
					t.Fatalf("Trash attempted before publication: %v", err)
				}
				return refusedTrash
			}
			ctx := context.Background()
			options := policy.Options{DeleteSource: true, FrameIntervalSeconds: 30}
			_, processErr := pipeline.Process(ctx, input, options)
			if _, err := os.Stat(input); err != nil {
				t.Fatalf("source not kept: %v", err)
			}
			if test.wantError != "" {
				if processErr == nil || !strings.Contains(processErr.Error(), test.wantError) || trashCalls != 0 {
					t.Fatalf("want %q before Trash, got %v / %d calls", test.wantError, processErr, trashCalls)
				}
				if _, err := os.Stat(output); !os.IsNotExist(err) {
					t.Fatalf("invalid result was published: %v", err)
				}
				return
			}
			if !errors.Is(processErr, refusedTrash) {
				t.Fatalf("expected a Trash failure after publication, got %v", processErr)
			}
			differentInterval := policy.Options{DeleteSource: true, FrameIntervalSeconds: 10}
			if _, err := pipeline.Process(ctx, input, differentInterval); err == nil || trashCalls != 1 {
				t.Fatalf("retry accepted a different interval: error=%v Trash calls=%d", err, trashCalls)
			}
			entries, err := os.ReadDir(output)
			if err != nil || len(entries) != 3 || !entries[0].IsDir() || entries[0].Name() != "frames" ||
				entries[1].Name() != "manifest.json" || entries[2].Name() != "transcript.md" {
				t.Fatalf("unexpected published files: %v, %v", entries, err)
			}
			transcriptPath := filepath.Join(output, "transcript.md")
			body, err := os.ReadFile(transcriptPath)
			if err != nil || string(body) != test.wantText {
				t.Fatalf("transcript %q: %v", body, err)
			}
			wantCalls := 0
			if test.name == "multitrack" {
				wantCalls = 1
			}
			frame := theOnlyJPEG(t, filepath.Join(output, "frames"))
			picture, err := os.ReadFile(frame)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(frame); err != nil {
				t.Fatal(err)
			}
			if _, err := pipeline.Process(ctx, input, options); err == nil || trashCalls != 1 {
				t.Fatalf("retry accepted a missing frame: error=%v Trash calls=%d", err, trashCalls)
			}
			if err := os.WriteFile(frame, picture, 0o600); err != nil {
				t.Fatal(err)
			}
			if test.name == "video-only" {
				// Retry a verified package published before speech-only formatting.
				manifestPath := filepath.Join(output, "manifest.json")
				payload, err := os.ReadFile(manifestPath)
				if err != nil {
					t.Fatal(err)
				}
				var saved transcriptManifest
				if err := json.Unmarshal(payload, &saved); err != nil {
					t.Fatal(err)
				}
				legacyBody := []byte(transcriptHeader("recording") + test.wantText)
				saved.TranscriptFormat = ""
				saved.TranscriptSHA256 = fmt.Sprintf("%x", sha256.Sum256(legacyBody))
				if err := os.WriteFile(transcriptPath, legacyBody, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := writeJSON(manifestPath, saved); err != nil {
					t.Fatal(err)
				}
			}
			trashPath := filepath.Join(dir, "restorable.mov")
			pipeline.Trash = func(_ context.Context, path string) error { return os.Rename(path, trashPath) }
			result, err := pipeline.Process(ctx, input, options)
			var totalBytes int64
			if walkErr := filepath.WalkDir(output, func(_ string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				totalBytes += info.Size()
				return nil
			}); walkErr != nil {
				t.Fatal(walkErr)
			}
			if err != nil || result.VideoPath != "" || result.TimelinePath != filepath.Join(output, "frames", "timeline.json") ||
				asrCalls != wantCalls || result.OutputBytes != totalBytes {
				t.Fatalf("verified retry did not reuse package: result=%+v ASR calls=%d error=%v", result, asrCalls, err)
			}
			if _, err := os.Stat(trashPath); err != nil {
				t.Fatalf("source not recoverable in fake Trash: %v", err)
			}
			if _, err := pipeline.Process(ctx, input, options); err != nil || asrCalls != wantCalls {
				t.Fatalf("post-Trash retry did not reuse package: ASR calls=%d error=%v", asrCalls, err)
			}
		})
	}
}

func theOnlyJPEG(t *testing.T, dir string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "*.jpg"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one frame on a static screen: %v, %v", matches, err)
	}
	return matches[0]
}
