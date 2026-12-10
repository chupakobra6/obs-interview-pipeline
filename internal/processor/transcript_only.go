package processor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

const (
	transcriptManifestVersion = 1
	framesDirName             = "frames"
	timelineFileName          = "timeline.json"
	noAudioTracks             = "no-audio-tracks"
	digitalSilence            = "digital-silence"
)

type transcriptManifest struct {
	Version              int                     `json:"version"`
	SourcePath           string                  `json:"source_path"`
	SourceIdentity       media.FileIdentity      `json:"source_identity"`
	SourceAudioTracks    int                     `json:"source_audio_tracks"`
	VisualSourceSHA256   string                  `json:"visual_source_sha256,omitempty"`
	VisualTimeline       *media.VisualTimeline   `json:"visual_timeline,omitempty"`
	TranscriptionSkipped string                  `json:"transcription_skipped,omitempty"`
	AudioVerification    media.AudioVerification `json:"audio_verification"`
	ASR                  asr.Result              `json:"asr"`
	TranscriptFormat     string                  `json:"transcript_format,omitempty"`
	CoverageNotes        []string                `json:"coverage_notes,omitempty"`
	TranscriptSHA256     string                  `json:"transcript_sha256"`
	Options              policy.Options          `json:"options"`
	CompletedAt          time.Time               `json:"completed_at"`
}

func (p Pipeline) processWithoutVideo(ctx context.Context, input, finalDir string, options policy.Options, expectedSource *media.FileIdentity) (Result, error) {
	if info, err := os.Lstat(finalDir); err == nil {
		if !info.IsDir() {
			return Result{}, fmt.Errorf("existing result is not a directory; source kept")
		}
		return p.finishWithoutVideo(ctx, input, finalDir, options, expectedSource)
	} else if !errors.Is(err, os.ErrNotExist) {
		return Result{}, fmt.Errorf("inspect existing result: %w", err)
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
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return Result{}, fmt.Errorf("create transcript workspace: %w", err)
	}
	defer os.RemoveAll(tempDir)

	saved := transcriptManifest{
		Version: transcriptManifestVersion, SourcePath: input, SourceIdentity: identity,
		SourceAudioTracks: source.AudioCount(), Options: options,
		TranscriptFormat: speechOnlyTranscriptFormat,
	}
	if options.FrameIntervalSeconds != 0 {
		framesDir := filepath.Join(tempDir, framesDirName)
		frameCtx, cancel := context.WithTimeout(ctx, compressionTimeout(source.DurationSeconds()))
		timeline, err := media.ExtractVisualContext(frameCtx, p.Config.FFmpegCommand, input, framesDir,
			time.Duration(options.FrameIntervalSeconds)*time.Second, source)
		cancel()
		if err != nil {
			return Result{}, fmt.Errorf("extract visual context; source kept: %w", err)
		}
		if err := syncDir(framesDir); err != nil {
			return Result{}, err
		}
		saved.VisualTimeline, saved.VisualSourceSHA256 = &timeline, sourceHash
	}
	if options.FrameIntervalSeconds != 0 && saved.SourceAudioTracks == 0 {
		saved.TranscriptionSkipped = noAudioTracks
	} else if err := p.transcribeWithoutVideo(ctx, input, filepath.Join(tempDir, "work"), sourceHash, source, &saved); err != nil {
		return Result{}, err
	}
	payload := []byte(saved.skipNote())
	if saved.TranscriptionSkipped == "" {
		payload, saved.CoverageNotes, err = cleanTranscript(saved.ASR)
		if err != nil {
			return Result{}, err
		}
	}
	transcriptPath := filepath.Join(tempDir, "transcript.md")
	if err := os.WriteFile(transcriptPath, payload, 0o600); err != nil {
		return Result{}, fmt.Errorf("write transcript: %w", err)
	}
	saved.ASR.Text = "" // Store the transcript body only in transcript.md.
	saved.TranscriptSHA256 = fmt.Sprintf("%x", sha256.Sum256(payload))
	saved.CompletedAt = time.Now()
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
	if saved.VisualTimeline != nil {
		entries, err := os.ReadDir(tempDir)
		if err != nil {
			return Result{}, err
		}
		if len(entries) != 3 || entries[0].Name() != framesDirName ||
			entries[1].Name() != "manifest.json" || entries[2].Name() != "transcript.md" {
			return Result{}, fmt.Errorf("unexpected staged output; source kept")
		}
	}
	if _, err := p.verifyTranscriptPackage(ctx, tempDir, filepath.Base(finalDir), &saved); err != nil {
		return Result{}, err
	}
	if err := validateSourceIdentity(input, identity); err != nil {
		return Result{}, fmt.Errorf("source changed during transcription: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := os.Rename(tempDir, finalDir); err != nil {
		return Result{}, fmt.Errorf("publish verified result: %w", err)
	}
	return p.finishWithoutVideo(ctx, input, finalDir, options, &identity)
}

func (p Pipeline) transcribeWithoutVideo(ctx context.Context, input, work, sourceHash string, source media.Probe, saved *transcriptManifest) error {
	if err := os.Mkdir(work, 0o700); err != nil {
		return fmt.Errorf("create temporary ASR workspace: %w", err)
	}
	mix := filepath.Join(work, "asr.flac")
	audioCtx, cancel := context.WithTimeout(ctx, compressionTimeout(source.DurationSeconds()))
	defer cancel()
	proof, err := p.prepareTranscriptionMix(audioCtx, input, mix, source)
	if err != nil {
		return err
	}
	if proof.SourceSHA256 != sourceHash {
		return fmt.Errorf("source content changed during audio preparation; source kept")
	}
	saved.AudioVerification = proof
	if saved.Options.FrameIntervalSeconds != 0 && proof.ActiveWindows == 0 {
		if err := media.VerifyDigitalSilence(audioCtx, p.Config.FFmpegCommand, input, source, proof); err != nil {
			return err
		}
		saved.TranscriptionSkipped = digitalSilence
	} else {
		cancel()
		transcriber, ok := p.Transcriber.(asr.CoverageReportTranscriber)
		if !ok {
			return fmt.Errorf("ASR does not support speech coverage reports; source kept")
		}
		mixDuration, err := proof.TranscriptionDuration(source.AudioCount())
		if err != nil {
			return err
		}
		result, err := transcribeWithTimeout(ctx, transcriber.TranscribeCoverageReport, mix, work, mixDuration)
		if err != nil {
			return err
		}
		if err := validateTranscribedDuration(result, mixDuration); err != nil {
			return err
		}
		if err := proof.ValidateOutput(ctx, mix); err != nil {
			return fmt.Errorf("ASR input changed during transcription: %w", err)
		}
		saved.ASR = result
	}
	if err := os.RemoveAll(work); err != nil {
		return fmt.Errorf("remove temporary ASR audio: %w", err)
	}
	return nil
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

// Reopen the exact saved proof and outputs before moving the source to Trash.
func (p Pipeline) finishWithoutVideo(ctx context.Context, input, finalDir string, options policy.Options, expectedSource *media.FileIdentity) (Result, error) {
	manifestPath := filepath.Join(finalDir, "manifest.json")
	manifestBytes, err := readRegularFile(manifestPath)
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
	current, err := media.InspectFileIdentity(input)
	sourcePresent := err == nil
	switch {
	case errors.Is(err, os.ErrNotExist):
		// The worker may have stopped after deletion but before finishing the job.
	case err != nil:
		return Result{}, err
	case current != saved.SourceIdentity:
		return Result{}, fmt.Errorf("source identity changed; source kept")
	default:
		if err := saved.verifySource(ctx, input); err != nil {
			return Result{}, fmt.Errorf("source no longer matches the verified input; source kept: %w", err)
		}
	}
	outputBytes, err := p.verifyTranscriptPackage(ctx, finalDir, filepath.Base(finalDir), &saved)
	if err != nil {
		return Result{}, err
	}
	var timelinePath string
	if saved.VisualTimeline != nil {
		timelinePath = filepath.Join(finalDir, framesDirName, timelineFileName)
		outputBytes += int64(len(manifestBytes))
	}
	if err := syncDir(p.Config.OutputDir); err != nil {
		return Result{}, err
	}
	if sourcePresent {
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
			return Result{}, fmt.Errorf("result published but moving source to Trash failed: %w", err)
		}
		if _, err := os.Lstat(input); err == nil {
			return Result{}, fmt.Errorf("source still present after Trash action")
		} else if !errors.Is(err, os.ErrNotExist) {
			return Result{}, fmt.Errorf("inspect source after Trash action: %w", err)
		}
	}
	return Result{
		SourcePath: input, FinalDir: finalDir, TranscriptPath: filepath.Join(finalDir, "transcript.md"),
		ManifestPath: manifestPath, TimelinePath: timelinePath,
		SourceBytes: saved.SourceIdentity.SizeBytes, OutputBytes: outputBytes, ASR: saved.ASR,
		AudioVerification: saved.AudioVerification, Options: options, CompletedAt: saved.CompletedAt,
	}, nil
}

func (m transcriptManifest) skipNote() string {
	switch m.TranscriptionSkipped {
	case noAudioTracks:
		return "_В записи нет аудиодорожек._\n"
	case digitalSilence:
		return "_Аудиодорожки содержат только цифровую тишину._\n"
	}
	return ""
}

func (m transcriptManifest) verifySource(ctx context.Context, path string) error {
	if m.TranscriptionSkipped != noAudioTracks {
		return m.AudioVerification.ValidateSource(ctx, path)
	}
	digest, err := media.FileSHA256(ctx, path)
	if err != nil {
		return err
	}
	if digest != m.VisualSourceSHA256 {
		return fmt.Errorf("visual source SHA256 mismatch")
	}
	return nil
}

func (p Pipeline) verifyTranscriptPackage(ctx context.Context, dir, title string, saved *transcriptManifest) (int64, error) {
	withFrames := saved.Options.FrameIntervalSeconds != 0
	if withFrames {
		digest, err := hex.DecodeString(saved.VisualSourceSHA256)
		if saved.VisualTimeline == nil || saved.VisualTimeline.IntervalMS != int64(saved.Options.FrameIntervalSeconds)*1000 ||
			err != nil || len(digest) != sha256.Size ||
			(saved.SourceAudioTracks != 0 && saved.VisualSourceSHA256 != saved.AudioVerification.SourceSHA256) {
			return 0, fmt.Errorf("published visual context does not match the selected source or interval; source kept")
		}
	} else if saved.VisualTimeline != nil || saved.VisualSourceSHA256 != "" || saved.TranscriptionSkipped != "" {
		return 0, fmt.Errorf("existing result belongs to a different mode; source kept")
	}
	payload, err := readVerifiedTranscript(filepath.Join(dir, "transcript.md"), saved.TranscriptSHA256)
	if err != nil {
		return 0, err
	}
	body := string(payload)
	switch saved.TranscriptFormat {
	case "":
		var ok bool
		body, ok = strings.CutPrefix(body, transcriptHeader(title))
		if !ok {
			return 0, fmt.Errorf("invalid published transcript; source kept")
		}
	case speechOnlyTranscriptFormat:
		if len(saved.CoverageNotes) != 0 && (saved.TranscriptionSkipped != "" || saved.ASR.ValidationStatus != asr.HarvestValidationUnconfirmed) {
			return 0, fmt.Errorf("published coverage notes conflict with ASR status; source kept")
		}
	default:
		return 0, fmt.Errorf("unsupported transcript format %q; source kept", saved.TranscriptFormat)
	}
	switch saved.TranscriptionSkipped {
	case "":
		saved.ASR.Text = strings.TrimSpace(body)
		mixDuration, err := saved.AudioVerification.TranscriptionDuration(saved.SourceAudioTracks)
		if err != nil {
			return 0, err
		}
		if err := validateTranscribedDuration(saved.ASR, mixDuration); err != nil {
			return 0, err
		}
		if err := saved.ASR.ValidateLanguage(p.Config.TranscriptionLanguage); err != nil {
			return 0, fmt.Errorf("validate published ASR language; source kept: %w", err)
		}
		if saved.TranscriptFormat == speechOnlyTranscriptFormat && saved.ASR.ValidationStatus == asr.HarvestValidationUnconfirmed {
			if err := verifyCoverageTranscript(saved.ASR.Text); err != nil {
				return 0, err
			}
		}
	case noAudioTracks, digitalSilence:
		if saved.ASR.SpeechDetected || saved.ASR.Text != "" {
			return 0, fmt.Errorf("transcription skip conflicts with published ASR; source kept")
		}
		if saved.TranscriptionSkipped == noAudioTracks {
			if saved.SourceAudioTracks != 0 || saved.AudioVerification.Complete {
				return 0, fmt.Errorf("audio track counts conflict with the skip reason; source kept")
			}
		} else if err := saved.AudioVerification.ValidateSilentTranscriptionMix(saved.SourceAudioTracks); err != nil {
			return 0, err
		}
		if body != saved.skipNote() {
			return 0, fmt.Errorf("transcript does not match the skip reason; source kept")
		}
	default:
		return 0, fmt.Errorf("unknown transcription skip reason; source kept")
	}
	total := int64(len(payload))
	if withFrames {
		framesDir := filepath.Join(dir, framesDirName)
		if err := media.VerifyVisualContext(ctx, framesDir, *saved.VisualTimeline); err != nil {
			return 0, fmt.Errorf("verify visual context; source kept: %w", err)
		}
		entries, err := os.ReadDir(framesDir)
		if err != nil {
			return 0, err
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				return 0, err
			}
			total += info.Size()
		}
	}
	return total, nil
}

func moveToTrash(ctx context.Context, path string) error {
	output, err := process.CombinedOutput(exec.CommandContext(ctx, "/usr/bin/trash", "--stopOnError", path))
	if err != nil {
		return fmt.Errorf("macOS Trash: %w: %s", err, compact(output))
	}
	return nil
}

func readVerifiedTranscript(path, digest string) ([]byte, error) {
	payload, err := readRegularFile(path)
	if err != nil {
		return nil, fmt.Errorf("read published transcript: %w", err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(payload)) != digest {
		return nil, fmt.Errorf("published transcript differs from its verification; source kept")
	}
	return payload, nil
}

func readRegularFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file; source kept", path)
	}
	return os.ReadFile(path)
}
