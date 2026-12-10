package processor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
)

type coverageTranscriberFunc func(context.Context, string, string) (asr.Result, error)

func (fn coverageTranscriberFunc) TranscribeCoverageReport(ctx context.Context, input, work string) (asr.Result, error) {
	return fn(ctx, input, work)
}

func (fn coverageTranscriberFunc) Transcribe(context.Context, string, string) (asr.Result, error) {
	return asr.Result{}, errors.New("transcript-only mode must not use the normal ASR contract")
}

func TestTranscriptOnlyDeletionGate(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	input, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(input, "fixture.mp4")
	args := []string{"-v", "error", "-f", "lavfi", "-i", "color=s=128x72:d=4",
		"-f", "lavfi", "-i", "sine=f=430:r=48000:d=1",
		"-f", "lavfi", "-i", "sine=f=980:r=48000:d=4",
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:v", "mpeg4", "-c:a", "aac", fixture}
	if data, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("make recording: %v: %s", err, data)
	}
	recordingBytes, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(t.TempDir())
	cfg.AllowedInputDir, cfg.OutputDir = input, filepath.Join(input, "output")
	cfg.FFmpegCommand, cfg.FFprobeCommand = ffmpeg, ffprobe
	options := policy.Options{TranscriptOnly: true, DeleteSource: true}
	ctx := context.Background()
	const speech = "Проверка начала, середины и конца."
	const note = "[00:00:00.500–00:00:01.000] Обнаружена продолжительная речь, но распознано слишком мало слов для этого интервала."
	const annotatedSpeech = harvestCoverageHeading + "\n\n" + note + "\n" + speech

	for _, test := range []struct {
		name        string
		status      string
		diagnostics string
		errContains string
	}{
		{"tail-only-proof", "coverage-validated", `{"source_audio_duration_seconds":4}`, "valid speech coverage report"},
		{"unconfirmed-without-evidence", "speech-coverage-unconfirmed", `{"source_audio_duration_seconds":4}`, "lacks diagnostics evidence"},
		{"contradictory-evidence", "full-speech-coverage-validated", `{"source_audio_duration_seconds":4,"speech_coverage_unconfirmed":true}`, "conflicts with diagnostics"},
		{"short-decode", "full-speech-coverage-validated", `{"source_audio_duration_seconds":1}`, "verified mix"},
		{"wrong-script", "speech-coverage-unconfirmed", `{"source_audio_duration_seconds":4,"speech_coverage_unconfirmed":true}`, "no Cyrillic"},
		{"retry", "full-speech-coverage-validated", `{"source_audio_duration_seconds":4}`, ""},
		{"unconfirmed-retry", "speech-coverage-unconfirmed", `{"source_audio_duration_seconds":4,"speech_coverage_unconfirmed":true}`, ""},
		{"legacy-retry", "speech-coverage-unconfirmed", `{"source_audio_duration_seconds":4,"speech_coverage_unconfirmed":true}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := filepath.Join(input, test.name+".mp4")
			if err := os.WriteFile(source, recordingBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			pipeline := New(cfg)
			pipeline.Compressor = nil // The transcript mode must not need a video encoder.
			calls := 0
			pipeline.Transcriber = coverageTranscriberFunc(func(_ context.Context, mix, _ string) (asr.Result, error) {
				calls++
				if filepath.Ext(mix) != ".flac" {
					t.Fatalf("ASR did not receive the verified lossless mix: %s", mix)
				}
				result := syntheticTranscript(speech)
				result.ValidationStatus = test.status
				languageDiagnostics := russianScriptDiagnostics
				if test.status == asr.HarvestValidationUnconfirmed {
					result.Text = annotatedSpeech
					languageDiagnostics = `"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":28,"latin_letters":0,"other_letters":0},"grounded_transcript_scripts":{"cyrillic_letters":10,"latin_letters":0,"other_letters":0}`
				}
				if test.name == "wrong-script" {
					result.Text = harvestCoverageHeading + "\n\n" + note + "\nOnly English words."
					languageDiagnostics = `"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":0,"latin_letters":16,"other_letters":0},"grounded_transcript_scripts":{"cyrillic_letters":0,"latin_letters":16,"other_letters":0}`
				}
				result.Diagnostics = []byte(strings.TrimSuffix(test.diagnostics, "}") + "," + languageDiagnostics + "}")
				return result, nil
			})
			output := filepath.Join(cfg.OutputDir, test.name)
			refuseDelete := errors.New("simulated source removal error")
			pipeline.Trash = func(_ context.Context, path string) error {
				if path != source {
					t.Fatalf("unexpected removal path: %s", path)
				}
				entries, err := os.ReadDir(output)
				if err != nil || len(entries) != 2 || entries[0].Name() != "manifest.json" || entries[1].Name() != "transcript.md" {
					t.Fatalf("unexpected published files: %v, %v", entries, err)
				}
				return refuseDelete
			}
			_, processErr := pipeline.Process(ctx, source, options)
			if _, err := os.Stat(source); err != nil {
				t.Fatalf("source not kept: %v", err)
			}
			if test.errContains != "" {
				if processErr == nil || !strings.Contains(processErr.Error(), test.errContains) {
					t.Fatalf("expected %q, got %v", test.errContains, processErr)
				}
				if _, err := os.Stat(output); !os.IsNotExist(err) {
					t.Fatalf("bad ASR result was published: %v", err)
				}
				return
			}
			if !errors.Is(processErr, refuseDelete) {
				t.Fatalf("expected deletion failure after publication, got %v", processErr)
			}
			transcript := filepath.Join(output, "transcript.md")
			saved, err := os.ReadFile(transcript)
			if err != nil {
				t.Fatal(err)
			}
			want := speech + "\n"
			if test.status == asr.HarvestValidationUnconfirmed {
				want = "[00:00:00.500] " + want
			}
			if string(saved) != want {
				t.Fatalf("transcript = %q, want %q", saved, want)
			}
			manifestPath := filepath.Join(output, "manifest.json")
			evidence, err := os.ReadFile(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			var proof transcriptManifest
			if err := json.Unmarshal(evidence, &proof); err != nil {
				t.Fatal(err)
			}
			if proof.TranscriptFormat != speechOnlyTranscriptFormat || proof.ASR.ValidationStatus != test.status || proof.ASR.Text != "" {
				t.Fatalf("invalid persisted ASR evidence: %+v", proof.ASR)
			}
			if test.status == asr.HarvestValidationUnconfirmed {
				if len(proof.CoverageNotes) != 1 || proof.CoverageNotes[0] != note {
					t.Fatalf("uncertainty annotation missing from manifest: %v", proof.CoverageNotes)
				}
			}
			if test.name == "legacy-retry" {
				saved = []byte(transcriptHeader(test.name) + annotatedSpeech + "\n")
				proof.TranscriptSHA256 = fmt.Sprintf("%x", sha256.Sum256(saved))
				proof.TranscriptFormat = ""
				proof.CoverageNotes = nil
				if err := writeJSON(manifestPath, proof); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(transcript, []byte("damaged"), 0o600); err != nil {
				t.Fatal(err)
			}
			trashPath := filepath.Join(input, test.name+"-trash.mp4")
			pipeline.Trash = func(_ context.Context, path string) error { return os.Rename(path, trashPath) }
			if _, err := pipeline.Process(ctx, source, options); err == nil || !strings.Contains(err.Error(), "differs from its verification") {
				t.Fatalf("retry accepted a damaged transcript: %v", err)
			}
			if _, err := os.Stat(source); err != nil {
				t.Fatalf("retry deleted original with damaged transcript: %v", err)
			}
			if err := os.WriteFile(transcript, saved, 0o600); err != nil {
				t.Fatal(err)
			}
			// A policy change must not let an old publication authorize a new move to Trash.
			pipeline.Config.TranscriptionLanguage = "en"
			if _, err := pipeline.Process(ctx, source, options); err == nil || !strings.Contains(err.Error(), "published ASR language") {
				t.Fatalf("retry accepted a transcript under a different language policy: %v", err)
			}
			if _, err := os.Stat(source); err != nil {
				t.Fatalf("retry deleted original with a different language policy: %v", err)
			}
			pipeline.Config.TranscriptionLanguage = "ru"
			original, err := os.Stat(source)
			if err != nil {
				t.Fatal(err)
			}
			changed := append([]byte(nil), recordingBytes...)
			changed[len(changed)-1] ^= 1
			replaceContent := func(content []byte) {
				t.Helper()
				if err := os.WriteFile(source, content, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(source, original.ModTime(), original.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			replaceContent(changed)
			if _, err := pipeline.Process(ctx, source, options); err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
				t.Fatalf("retry accepted changed source bytes: %v", err)
			}
			replaceContent(recordingBytes)
			result, err := pipeline.Process(ctx, source, options)
			if err != nil || result.VideoPath != "" || result.AudioVerification.SourceTracks != 2 || calls != 1 || result.ASR.ValidationStatus != test.status {
				t.Fatalf("retry did not finish using the published proof: result=%+v calls=%d err=%v", result, calls, err)
			}
			if _, err := os.Stat(source); !os.IsNotExist(err) {
				t.Fatalf("verified source not deleted: %v", err)
			}
			if _, err := os.Stat(trashPath); err != nil {
				t.Fatalf("source was not moved to fake Trash: %v", err)
			}
			if _, err := pipeline.Process(ctx, source, options); err != nil || calls != 1 {
				t.Fatalf("retry after source deletion not recognized: calls=%d err=%v", calls, err)
			}
		})
	}
}
