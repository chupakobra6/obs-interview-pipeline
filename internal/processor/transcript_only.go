package processor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
	"github.com/chupakobra6/obs-interview-pipeline/internal/media"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
	"github.com/chupakobra6/obs-interview-pipeline/internal/process"
)

const transcriptManifestVersion = 1

type transcriptManifest struct {
	Version           int                     `json:"version"`
	SourcePath        string                  `json:"source_path"`
	SourceIdentity    media.FileIdentity      `json:"source_identity"`
	SourceAudioTracks int                     `json:"source_audio_tracks"`
	AudioVerification media.AudioVerification `json:"audio_verification"`
	ASR               asr.Result              `json:"asr"`
	TranscriptSHA256  string                  `json:"transcript_sha256"`
	Options           policy.Options          `json:"options"`
	CompletedAt       time.Time               `json:"completed_at"`
}

func (p Pipeline) processTranscriptOnly(ctx context.Context, input, finalDir string, options policy.Options, expectedSource *media.FileIdentity) (Result, error) {
	if info, err := os.Lstat(finalDir); err == nil {
		if !info.IsDir() {
			return Result{}, fmt.Errorf("existing result is not a directory; source kept")
		}
		return p.finishTranscriptOnly(ctx, input, finalDir, options, expectedSource)
	} else if !errors.Is(err, os.ErrNotExist) {
		return Result{}, fmt.Errorf("inspect existing result: %w", err)
	}

	transcriber, ok := p.Transcriber.(asr.CoverageReportTranscriber)
	if !ok {
		return Result{}, fmt.Errorf("ASR does not support speech coverage reports; source kept")
	}
	identity, err := media.InspectFileIdentity(input)
	if err != nil {
		return Result{}, err
	}
	if expectedSource != nil && *expectedSource != identity {
		return Result{}, fmt.Errorf("source changed after enqueue; source kept")
	}
	sourceHash, err := media.FileSHA256(ctx, input)
	if err != nil {
		return Result{}, fmt.Errorf("hash source before transcription: %w", err)
	}
	source, err := p.Probe(ctx, p.Config.FFprobeCommand, input)
	if err != nil {
		return Result{}, fmt.Errorf("probe source: %w", err)
	}
	if err := os.MkdirAll(p.Config.OutputDir, 0o700); err != nil {
		return Result{}, fmt.Errorf("create output root: %w", err)
	}
	// The CLI runs processing under the queue lock. Keep this workspace
	// separate from video checkpoints and reclaim an interrupted attempt.
	tempDir := p.processingDir(input) + "-transcript"
	if err := os.RemoveAll(tempDir); err != nil {
		return Result{}, fmt.Errorf("reset transcript workspace: %w", err)
	}
	work := filepath.Join(tempDir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		return Result{}, fmt.Errorf("create transcript workspace: %w", err)
	}
	defer os.RemoveAll(tempDir)

	mix := filepath.Join(work, "asr.flac")
	audioCtx, cancel := context.WithTimeout(ctx, compressionTimeout(source.DurationSeconds()))
	proof, err := p.prepareTranscriptionMix(audioCtx, input, mix, source)
	cancel()
	if err != nil {
		return Result{}, err
	}
	if proof.SourceSHA256 != sourceHash {
		return Result{}, fmt.Errorf("source content changed during audio preparation; source kept")
	}
	mixDuration, err := proof.TranscriptionDuration(source.AudioCount())
	if err != nil {
		return Result{}, err
	}
	asrResult, err := transcribeWithTimeout(ctx, transcriber.TranscribeCoverageReport, mix, work, mixDuration)
	if err != nil {
		return Result{}, err
	}
	if err := validateTranscribedDuration(asrResult, mixDuration); err != nil {
		return Result{}, err
	}
	if err := asrResult.ValidateLanguage(p.Config.TranscriptionLanguage); err != nil {
		return Result{}, fmt.Errorf("validate ASR language; source kept: %w", err)
	}
	if err := proof.ValidateOutput(ctx, mix); err != nil {
		return Result{}, fmt.Errorf("ASR input changed during transcription: %w", err)
	}
	if err := os.RemoveAll(work); err != nil {
		return Result{}, fmt.Errorf("remove temporary ASR audio: %w", err)
	}
	payload, err := transcriptPayload(filepath.Base(finalDir), asrResult)
	if err != nil {
		return Result{}, err
	}
	transcriptPath := filepath.Join(tempDir, "transcript.md")
	if err := os.WriteFile(transcriptPath, payload, 0o600); err != nil {
		return Result{}, fmt.Errorf("write transcript: %w", err)
	}
	asrResult.Text = "" // Store the transcript body only in transcript.md.
	saved := transcriptManifest{
		Version: transcriptManifestVersion, SourcePath: input, SourceIdentity: identity,
		SourceAudioTracks: source.AudioCount(), AudioVerification: proof, ASR: asrResult,
		TranscriptSHA256: fmt.Sprintf("%x", sha256.Sum256(payload)), Options: options, CompletedAt: time.Now(),
	}
	manifestPath := filepath.Join(tempDir, "manifest.json")
	if err := writeJSON(manifestPath, saved); err != nil {
		return Result{}, err
	}
	for _, path := range []string{transcriptPath, manifestPath} {
		if err := syncFile(path); err != nil {
			return Result{}, err
		}
	}
	if err := syncDir(tempDir); err != nil {
		return Result{}, err
	}
	if err := validateSourceIdentity(input, identity); err != nil {
		return Result{}, fmt.Errorf("source changed during transcription: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := os.Rename(tempDir, finalDir); err != nil {
		return Result{}, fmt.Errorf("publish verified transcript: %w", err)
	}
	return p.finishTranscriptOnly(ctx, input, finalDir, options, &identity)
}

func (p Pipeline) prepareTranscriptionMix(ctx context.Context, input, mix string, source media.Probe) (media.AudioVerification, error) {
	trackCount := source.AudioCount()
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-xerror"}
	if trackCount < 1 || trackCount > media.MaxAudioTracks {
		return media.AudioVerification{}, fmt.Errorf("unsupported ASR source audio track count: %d", trackCount)
	}
	// One independent demuxer per track prevents the shared-input early EOF
	// seen on multi-track OBS recordings. Encode only the lossless audio mix.
	for range trackCount {
		args = append(args, "-err_detect", "explode", "-threads", "1", "-i", input)
	}
	args = append(args, "-filter_complex", mergedAudioFilter(trackCount, 0), "-map", "[aout]",
		"-map_metadata", "-1", "-map_chapters", "-1", "-c:a", "flac", "-sample_fmt", "s32", mix)
	output, err := process.CombinedOutput(exec.CommandContext(ctx, p.Config.FFmpegCommand, args...))
	if err != nil {
		return media.AudioVerification{}, fmt.Errorf("prepare lossless ASR mix: %w: %s", err, compact(output))
	}
	if detail := compact(output); detail != "" {
		return media.AudioVerification{}, fmt.Errorf("prepare lossless ASR mix reported a media error: %s", detail)
	}
	mixProbe, err := p.Probe(ctx, p.Config.FFprobeCommand, mix)
	if err != nil {
		return media.AudioVerification{}, fmt.Errorf("probe lossless ASR mix: %w", err)
	}
	if len(mixProbe.Streams) != 1 || mixProbe.AudioCount() != 1 || mixProbe.Streams[0].CodecName != "flac" || mixProbe.Streams[0].Channels != 2 {
		return media.AudioVerification{}, fmt.Errorf("expected a single stereo FLAC stream for ASR")
	}
	return media.VerifyTranscriptionMix(ctx, p.Config.FFmpegCommand, input, mix, source, mixProbe)
}

func validateTranscribedDuration(result asr.Result, mixDuration float64) error {
	duration, err := result.CoverageReportDuration()
	if err != nil {
		return err
	}
	if math.Abs(mixDuration-duration) > 0.150 {
		return fmt.Errorf("ASR decoded %.3fs but the verified mix is %.3fs; source kept", duration, mixDuration)
	}
	return nil
}

// Reopen the exact saved proof and transcript before moving the source to Trash.
func (p Pipeline) finishTranscriptOnly(ctx context.Context, input, finalDir string, options policy.Options, expectedSource *media.FileIdentity) (Result, error) {
	manifestPath := filepath.Join(finalDir, "manifest.json")
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return Result{}, fmt.Errorf("read published transcript verification: %w", err)
	}
	var saved transcriptManifest
	if err := json.Unmarshal(manifestBytes, &saved); err != nil {
		return Result{}, fmt.Errorf("decode published transcript verification: %w", err)
	}
	if saved.Version != transcriptManifestVersion || saved.SourcePath != input || saved.Options != options {
		return Result{}, fmt.Errorf("existing result belongs to a different source or mode; source kept")
	}
	if expectedSource != nil && *expectedSource != saved.SourceIdentity {
		return Result{}, fmt.Errorf("published transcript belongs to a different source identity; source kept")
	}
	transcriptPath := filepath.Join(finalDir, "transcript.md")
	payload, err := readVerifiedTranscript(transcriptPath, saved.TranscriptSHA256)
	if err != nil {
		return Result{}, err
	}
	body, ok := strings.CutPrefix(string(payload), transcriptHeader(filepath.Base(finalDir)))
	if !ok {
		return Result{}, fmt.Errorf("invalid published transcript; source kept")
	}
	saved.ASR.Text = strings.TrimSpace(body)
	mixDuration, err := saved.AudioVerification.TranscriptionDuration(saved.SourceAudioTracks)
	if err != nil {
		return Result{}, err
	}
	if err := validateTranscribedDuration(saved.ASR, mixDuration); err != nil {
		return Result{}, err
	}
	if err := saved.ASR.ValidateLanguage(p.Config.TranscriptionLanguage); err != nil {
		return Result{}, fmt.Errorf("validate published ASR language; source kept: %w", err)
	}
	if err := syncDir(p.Config.OutputDir); err != nil {
		return Result{}, err
	}
	current, err := media.InspectFileIdentity(input)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// The worker may have stopped after deletion but before finishing the job.
	case err != nil:
		return Result{}, err
	case current != saved.SourceIdentity:
		return Result{}, fmt.Errorf("source identity changed; source kept")
	default:
		if err := saved.AudioVerification.ValidateSource(ctx, input); err != nil {
			return Result{}, fmt.Errorf("source no longer matches the verified input; source kept: %w", err)
		}
		if _, err := readVerifiedTranscript(transcriptPath, saved.TranscriptSHA256); err != nil {
			return Result{}, err
		}
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if p.Trash == nil {
			return Result{}, fmt.Errorf("trash action unavailable; source kept")
		}
		if err := validateSourceIdentity(input, saved.SourceIdentity); err != nil {
			return Result{}, fmt.Errorf("refuse to move source to Trash: %w", err)
		}
		if err := p.Trash(ctx, input); err != nil {
			return Result{}, fmt.Errorf("transcript published but moving source to Trash failed: %w", err)
		}
		if _, err := os.Lstat(input); err == nil {
			return Result{}, fmt.Errorf("source still present after Trash action")
		} else if !errors.Is(err, os.ErrNotExist) {
			return Result{}, fmt.Errorf("inspect source after Trash action: %w", err)
		}
	}
	return Result{
		SourcePath: input, FinalDir: finalDir, TranscriptPath: transcriptPath, ManifestPath: manifestPath,
		SourceBytes: saved.SourceIdentity.SizeBytes, OutputBytes: int64(len(payload)), ASR: saved.ASR,
		AudioVerification: saved.AudioVerification, Options: options, CompletedAt: saved.CompletedAt,
	}, nil
}

func moveToTrash(ctx context.Context, path string) error {
	output, err := process.CombinedOutput(exec.CommandContext(ctx, "/usr/bin/trash", "--stopOnError", path))
	if err != nil {
		return fmt.Errorf("macOS Trash: %w: %s", err, compact(output))
	}
	return nil
}

func readVerifiedTranscript(path, digest string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect published transcript: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("published transcript is not a regular file; source kept")
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read published transcript: %w", err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(payload)) != digest {
		return nil, fmt.Errorf("published transcript differs from its verification; source kept")
	}
	return payload, nil
}
