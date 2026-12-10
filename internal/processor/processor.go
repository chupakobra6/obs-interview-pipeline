package processor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/media"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
	"github.com/chupakobra6/obs-interview-pipeline/internal/process"
)

const (
	manifestVersion              = 5
	legacyManifestVersion        = 4
	compressionCheckpointVersion = 3
	legacyCheckpointVersion      = 2
	minimumCompressionTimeout    = 2 * time.Minute
	minimumTranscriptionTimeout  = 3 * time.Minute
)

type Compressor interface {
	Compress(context.Context, string, string, media.Probe, policy.Options, EncodeSettings) (Compression, error)
}

// EncodeSettings selects one bounded encoding attempt.
type EncodeSettings struct {
	AudioBitrateKbps    int
	ForceVideoTranscode bool
	EdgeTrim            *media.EdgeRange
}

type CompressionAttempt struct {
	AudioBitrateKbps int    `json:"audio_bitrate_kbps"`
	VideoMode        string `json:"video_mode"`
	Error            string `json:"error"`
}

type Compression struct {
	FailedAttempts    []CompressionAttempt `json:"failed_attempts,omitempty"`
	VideoMode         string               `json:"video_mode"`
	VideoFilters      []string             `json:"video_filters,omitempty"`
	VideoBitrateKbps  int                  `json:"video_bitrate_kbps,omitempty"`
	AudioMode         string               `json:"audio_mode"`
	SourceAudioTracks int                  `json:"source_audio_tracks"`
	OutputAudioTracks int                  `json:"output_audio_tracks"`
	AudioBitrateKbps  int                  `json:"audio_bitrate_kbps"`
	EdgeTrim          *media.EdgeRange     `json:"edge_trim,omitempty"`
	EdgeTrimFallback  string               `json:"edge_trim_fallback,omitempty"`
}

type FFmpegCompressor struct {
	Config config.Config
}

func (c FFmpegCompressor) Compress(ctx context.Context, inputPath, outputPath string, source media.Probe, options policy.Options, settings EncodeSettings) (Compression, error) {
	compression, args, err := c.command(inputPath, outputPath, source, options, settings)
	if err != nil {
		return Compression{}, err
	}
	defer os.Remove(outputPath + ".progress")
	output, err := process.CombinedOutput(exec.CommandContext(ctx, c.Config.FFmpegCommand, args...))
	if err != nil {
		return Compression{}, fmt.Errorf("compress video: %w: %s", err, compact(output))
	}
	if settings.EdgeTrim != nil && len(bytes.TrimSpace(output)) != 0 {
		return Compression{}, fmt.Errorf("compress trimmed video reported a media error: %s", compact(output))
	}
	return compression, nil
}

func (c FFmpegCompressor) command(inputPath, outputPath string, source media.Probe, options policy.Options, settings EncodeSettings) (Compression, []string, error) {
	if err := options.Validate(); err != nil {
		return Compression{}, nil, err
	}
	if !allowedAudioBitrate(c.Config.AudioBitrateKbps, settings.AudioBitrateKbps) {
		return Compression{}, nil, fmt.Errorf("unsupported AAC bitrate %d", settings.AudioBitrateKbps)
	}
	video, ok := source.Video()
	if !ok {
		return Compression{}, nil, fmt.Errorf("source has no video stream")
	}
	if source.AudioCount() == 0 {
		return Compression{}, nil, fmt.Errorf("source has no audio stream")
	}
	edge := settings.EdgeTrim
	sameFrameRate := media.MatchesFrameRate(video, c.Config.OutputFPS)
	filters := make([]string, 0, 4)
	if video.Width != c.Config.OutputWidth || video.Height != c.Config.OutputHeight {
		filters = append(filters, fmt.Sprintf("scale=%d:%d:flags=lanczos", c.Config.OutputWidth, c.Config.OutputHeight))
	}
	if !sameFrameRate {
		filters = append(filters, fmt.Sprintf("fps=%d", c.Config.OutputFPS))
	}
	if edge != nil {
		if !edge.Trimmed() || edge.Validate() != nil || (edge.FrameStep == 1) != sameFrameRate {
			return Compression{}, nil, fmt.Errorf("invalid compression trim range")
		}
		// Where conversion is needed, keep the full input available to the
		// original fps filter so it selects exactly the same presentation frames.
		trim := fmt.Sprintf("trim=start_frame=%d", edge.StartFrame/edge.FrameStep)
		if edge.End < edge.SourceDuration {
			trim += fmt.Sprintf(":end_frame=%d", edge.EndFrame/edge.FrameStep)
		}
		filters = append(filters, trim, "setpts=PTS-STARTPTS")
	}
	copyVideo := !settings.ForceVideoTranscode && video.CodecName == "hevc" && len(filters) == 0
	videoMode := "transcode"
	if copyVideo {
		videoMode = "copy"
	}
	compression := Compression{
		VideoMode:         videoMode,
		VideoFilters:      filters,
		AudioMode:         options.AudioMode,
		SourceAudioTracks: source.AudioCount(),
		OutputAudioTracks: source.AudioCount(),
		AudioBitrateKbps:  settings.AudioBitrateKbps,
		EdgeTrim:          edge,
	}
	if options.AudioMode == policy.AudioMerge {
		compression.OutputAudioTracks = 1
	}
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
	}
	if edge != nil {
		args = append(args, "-xerror", "-copyts", "-start_at_zero")
	}
	// Every audio decoder owns an independent demuxer. A shared demuxer can
	// stop AAC inputs early in both preserve and merge modes.
	for range source.AudioCount() + 1 {
		if edge != nil {
			args = append(args, "-err_detect", "explode")
		}
		args = append(args, "-i", inputPath)
	}
	args = append(args, "-map", "0:v:0", "-map_metadata", "0", "-map_chapters", "0")
	if options.AudioMode == policy.AudioMerge && source.AudioCount() > 1 {
		filter, outputLabel := mergedAudioFilter(source.AudioCount(), 1), "[aout]"
		if edge != nil {
			filter += ";[aout]" + trimAudioFilter(*edge) + "[trimmed]"
			outputLabel = "[trimmed]"
		}
		args = append(args, "-filter_complex", filter, "-map", outputLabel)
	} else {
		for index := 0; index < source.AudioCount(); index++ {
			args = append(args, "-map", fmt.Sprintf("%d:a:%d", index+1, index))
		}
		if edge != nil {
			args = append(args, "-af", "aresample=48000:async=1:first_pts=0,"+trimAudioFilter(*edge))
		}
	}
	if len(filters) > 0 {
		args = append(args, "-vf", strings.Join(filters, ","))
	}
	if edge != nil {
		args = append(args, "-fps_mode:v", "passthrough")
	}
	if copyVideo {
		args = append(args, "-c:v", "copy", "-tag:v", "hvc1")
	} else {
		duration := source.DurationSeconds()
		if edge != nil {
			duration = edge.Duration().Seconds()
		}
		videoBitrateKbps, err := c.videoBitrateKbps(source.SizeBytes(), duration, compression.OutputAudioTracks, settings.AudioBitrateKbps)
		if err != nil {
			return Compression{}, nil, err
		}
		compression.VideoBitrateKbps = videoBitrateKbps
		args = append(args,
			"-c:v", "hevc_videotoolbox", "-tag:v", "hvc1",
			"-b:v", fmt.Sprintf("%dk", videoBitrateKbps),
			"-maxrate", fmt.Sprintf("%dk", videoBitrateKbps),
			"-bufsize", fmt.Sprintf("%dk", videoBitrateKbps*2),
			// Offline encoding must retain frames even when the bitrate budget
			// is tight. Real-time VideoToolbox can silently discard them.
			"-realtime", "0", "-prio_speed", "1",
		)
	}
	args = append(args,
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", settings.AudioBitrateKbps),
		"-max_muxing_queue_size", "4096",
		"-movflags", "+faststart",
		"-stats_period", "1", "-progress", outputPath+".progress",
		outputPath,
	)
	return compression, args, nil
}

func trimAudioFilter(edge media.EdgeRange) string {
	start, end := edge.AudioFrames()
	filter := fmt.Sprintf("atrim=start_sample=%d", start)
	if end > 0 {
		filter += fmt.Sprintf(":end_sample=%d", end)
	}
	return filter + ",asetpts=N/SR/TB"
}

func mergedAudioFilter(trackCount, firstInput int) string {
	inputs := make([]string, 0, trackCount)
	preparation := make([]string, 0, trackCount)
	for index := range trackCount {
		preparation = append(preparation, fmt.Sprintf("[%d:a:%d]aresample=48000:async=1:first_pts=0,aformat=channel_layouts=stereo[a%d]", firstInput+index, index, index))
		inputs = append(inputs, fmt.Sprintf("[a%d]", index))
	}
	// A fixed gain keeps the remaining tracks at the same level when a
	// microphone track ends. Verification mixes decoded tracks independently.
	return strings.Join(preparation, ";") + fmt.Sprintf(";%samix=inputs=%d:duration=longest:normalize=0,volume=1/%d[aout]", strings.Join(inputs, ""), trackCount, trackCount)
}

func (c FFmpegCompressor) videoBitrateKbps(sourceBytes int64, duration float64, outputAudioTracks, audioBitrateKbps int) (int, error) {
	if duration <= 0 || sourceBytes <= 0 {
		return 0, fmt.Errorf("source size and duration are required for bounded compression")
	}
	// Reserve two percentage points for MP4 muxing variance so the configured
	// maximum is a practical upper bound instead of an optimistic media target.
	mediaPercent := c.Config.MaxOutputSizePercent - 2
	totalTargetKbps := int(float64(sourceBytes) * 8 / duration / 1000 * float64(mediaPercent) / 100)
	videoTargetKbps := totalTargetKbps - outputAudioTracks*audioBitrateKbps
	if videoTargetKbps < 128 {
		return 0, fmt.Errorf("source bitrate is too low for bounded HEVC compression")
	}
	return videoTargetKbps, nil
}

type ProbeFunc func(context.Context, string, string) (media.Probe, error)
type RemoveFunc func(string) error
type TrashFunc func(context.Context, string) error
type AudioVerifyFunc func(context.Context, string, string, string, media.Probe, media.Probe, bool) (media.AudioVerification, error)
type VideoVerifyFunc func(context.Context, string, string, string, media.Probe, media.Probe) error
type EdgeRangeFunc func(context.Context, string, string, media.Probe, int) (media.EdgeRange, error)

type Pipeline struct {
	Config          config.Config
	Transcriber     asr.Transcriber
	Compressor      Compressor
	Probe           ProbeFunc
	Remove          RemoveFunc
	Trash           TrashFunc
	VerifyAudio     AudioVerifyFunc
	VerifyVideo     VideoVerifyFunc
	DetectEdgeRange EdgeRangeFunc
}

type Result struct {
	SourcePath        string                  `json:"source_path"`
	FinalDir          string                  `json:"final_dir"`
	VideoPath         string                  `json:"video_path,omitempty"`
	TimelinePath      string                  `json:"timeline_path,omitempty"`
	TranscriptPath    string                  `json:"transcript_path"`
	ManifestPath      string                  `json:"manifest_path"`
	SourceBytes       int64                   `json:"source_bytes"`
	OutputBytes       int64                   `json:"output_bytes"`
	ASR               asr.Result              `json:"asr"`
	Compression       Compression             `json:"compression"`
	AudioVerification media.AudioVerification `json:"audio_verification"`
	Options           policy.Options          `json:"options"`
	CompletedAt       time.Time               `json:"completed_at"`
}

type manifest struct {
	Version             int                     `json:"version"`
	SourcePath          string                  `json:"source_path"`
	SourceIdentity      media.FileIdentity      `json:"source_identity"`
	SourceProbe         media.Probe             `json:"source_probe"`
	OutputProbe         media.Probe             `json:"output_probe"`
	ASR                 asr.Result              `json:"asr"`
	Compression         Compression             `json:"compression"`
	AudioVerification   media.AudioVerification `json:"audio_verification"`
	VideoPlaybackSHA256 string                  `json:"video_playback_sha256,omitempty"`
	Options             policy.Options          `json:"options"`
	CompletedAt         time.Time               `json:"completed_at"`
}

type compressionSettings struct {
	OutputWidth          int `json:"output_width"`
	OutputHeight         int `json:"output_height"`
	OutputFPS            int `json:"output_fps"`
	MaxOutputSizePercent int `json:"max_output_size_percent"`
	AudioBitrateKbps     int `json:"audio_bitrate_kbps"`
}

type compressionCheckpoint struct {
	Version           int                     `json:"version"`
	SourcePath        string                  `json:"source_path"`
	SourceIdentity    media.FileIdentity      `json:"source_identity"`
	SourceProbe       media.Probe             `json:"source_probe"`
	OutputProbe       media.Probe             `json:"output_probe"`
	Compression       Compression             `json:"compression"`
	AudioVerification media.AudioVerification `json:"audio_verification"`
	Options           policy.Options          `json:"options"`
	Settings          compressionSettings     `json:"settings"`
}

func New(cfg config.Config) Pipeline {
	return Pipeline{
		Config:          cfg,
		Transcriber:     asr.Runner{Config: cfg},
		Compressor:      FFmpegCompressor{Config: cfg},
		Probe:           media.Inspect,
		Remove:          os.Remove,
		Trash:           moveToTrash,
		VerifyAudio:     media.VerifyAudio,
		VerifyVideo:     media.VerifyVideoPlayback,
		DetectEdgeRange: media.DetectSafeEdgeRange,
	}
}

func (p Pipeline) Process(ctx context.Context, inputPath string, options policy.Options) (Result, error) {
	return p.ProcessWithSource(ctx, inputPath, options, nil)
}

// ProcessWithSource binds queued work with an identity to the selected recording.
// Direct processing captures the identity as it starts.
func (p Pipeline) ProcessWithSource(ctx context.Context, inputPath string, options policy.Options, expectedSource *media.FileIdentity) (Result, error) {
	if err := options.Validate(); err != nil {
		return Result{}, err
	}
	resolvedInput, err := p.resolveInputPath(inputPath)
	if err != nil {
		return Result{}, err
	}
	stem := strings.TrimSuffix(filepath.Base(resolvedInput), filepath.Ext(resolvedInput))
	if strings.TrimSpace(stem) == "" {
		return Result{}, fmt.Errorf("input filename has no stem")
	}
	finalDir := filepath.Join(p.Config.OutputDir, stem)
	if options.WithoutVideo() {
		return p.processWithoutVideo(ctx, resolvedInput, finalDir, options, expectedSource)
	}
	finalVideo := filepath.Join(finalDir, "recording.mp4")
	finalTranscript := filepath.Join(finalDir, "transcript.md")
	finalManifest := filepath.Join(finalDir, "manifest.json")

	if _, err := os.Stat(finalDir); err == nil {
		return p.finishExisting(ctx, resolvedInput, finalDir, finalVideo, finalTranscript, finalManifest, options, expectedSource)
	} else if !os.IsNotExist(err) {
		return Result{}, fmt.Errorf("inspect final directory: %w", err)
	}
	initialSourceIdentity, err := media.InspectFileIdentity(resolvedInput)
	if err != nil {
		return Result{}, err
	}

	if expectedSource != nil && initialSourceIdentity != *expectedSource {
		return Result{}, fmt.Errorf("source changed after enqueue; source kept")
	}

	sourceProbe, err := p.Probe(ctx, p.Config.FFprobeCommand, resolvedInput)
	if err != nil {
		return Result{}, fmt.Errorf("probe source: %w", err)
	}
	if err := os.MkdirAll(p.Config.OutputDir, 0o700); err != nil {
		return Result{}, fmt.Errorf("create output root: %w", err)
	}
	tempDir := p.processingDir(resolvedInput)
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return Result{}, fmt.Errorf("create processing directory: %w", err)
	}
	tempVideo := filepath.Join(tempDir, "recording.mp4")
	tempTranscript := filepath.Join(tempDir, "transcript.md")
	tempManifest := filepath.Join(tempDir, "manifest.json")
	tempCheckpoint := filepath.Join(tempDir, "compression-checkpoint.json")
	workDir := filepath.Join(tempDir, "work")
	published := false
	defer func() {
		_ = os.RemoveAll(workDir)
		if !published {
			_ = os.Remove(tempTranscript)
			_ = os.Remove(tempManifest)
		}
	}()

	compression, outputProbe, audioVerification, err := p.ensureCompression(
		ctx,
		resolvedInput,
		tempDir,
		tempVideo,
		tempCheckpoint,
		initialSourceIdentity,
		sourceProbe,
		options,
	)
	if err != nil {
		return Result{}, err
	}
	verifyPlayback := options.DeleteSource || compression.EdgeTrim != nil
	if options.DeleteSource && compression.EdgeTrim == nil {
		if err := p.verifyVideoPlayback(ctx, resolvedInput, tempVideo, sourceProbe, outputProbe, compression.EdgeTrim); err != nil {
			// An audio-only checkpoint cannot authorize reusing video that failed playback.
			err = errors.Join(err, os.Remove(tempCheckpoint))
			return Result{}, fmt.Errorf("verify compressed video before publication; source kept: %w", err)
		}
	}
	if err := os.RemoveAll(workDir); err != nil && !os.IsNotExist(err) {
		return Result{}, fmt.Errorf("reset ASR work directory: %w", err)
	}
	asrInput, asrProbe := resolvedInput, sourceProbe
	asrInputSHA256 := audioVerification.SourceSHA256
	if compression.EdgeTrim != nil || (options.AudioMode == policy.AudioMerge && sourceProbe.AudioCount() > 1) {
		asrInput, asrProbe = tempVideo, outputProbe
		asrInputSHA256 = audioVerification.OutputSHA256
	}
	useASRMix := options.AudioMode == policy.AudioPreserve && sourceProbe.AudioCount() > 1
	var asrMixProof media.AudioVerification
	if useASRMix {
		// Keep the published tracks separate, but give Harvest one stream with all voices.
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			return Result{}, fmt.Errorf("create ASR mix workspace: %w", err)
		}
		mixPath := filepath.Join(workDir, "asr.flac")
		audioCtx, cancel := context.WithTimeout(ctx, compressionTimeout(asrProbe.DurationSeconds()))
		asrMixProof, err = p.prepareTranscriptionMix(audioCtx, asrInput, mixPath, asrProbe)
		cancel()
		if err != nil {
			return Result{}, fmt.Errorf("prepare verified ASR audio: %w", err)
		}
		if asrMixProof.SourceSHA256 != asrInputSHA256 {
			return Result{}, fmt.Errorf("ASR source content changed between compression and audio preparation; source kept")
		}
		asrInput = mixPath
	}
	asrResult, err := transcribeWithTimeout(ctx, p.Transcriber.Transcribe, asrInput, workDir, asrProbe.DurationSeconds())
	if err != nil {
		return Result{}, err
	}
	if useASRMix {
		if err := asrMixProof.ValidateOutput(ctx, asrInput); err != nil {
			return Result{}, fmt.Errorf("ASR input changed during transcription: %w", err)
		}
	}
	if err := asrResult.ValidateLanguage(p.Config.TranscriptionLanguage); err != nil {
		return Result{}, fmt.Errorf("validate ASR language; source kept: %w", err)
	}
	if err := writeTranscript(tempTranscript, stem, asrResult); err != nil {
		return Result{}, err
	}
	completedAt := time.Now()
	manifestValue := manifest{
		Version:           manifestVersion,
		SourcePath:        resolvedInput,
		SourceIdentity:    initialSourceIdentity,
		SourceProbe:       sourceProbe,
		OutputProbe:       outputProbe,
		ASR:               asrResult,
		Compression:       compression,
		AudioVerification: audioVerification,
		Options:           options,
		CompletedAt:       completedAt,
	}
	if verifyPlayback {
		manifestValue.VideoPlaybackSHA256 = audioVerification.OutputSHA256
	}
	if err := writeJSON(tempManifest, manifestValue); err != nil {
		return Result{}, err
	}
	if err := os.RemoveAll(workDir); err != nil && !os.IsNotExist(err) {
		return Result{}, fmt.Errorf("remove ASR work directory: %w", err)
	}
	if err := os.Remove(tempCheckpoint); err != nil && !os.IsNotExist(err) {
		return Result{}, fmt.Errorf("remove compression checkpoint: %w", err)
	}
	if err := syncFile(tempVideo); err != nil {
		return Result{}, err
	}
	if err := syncFile(tempTranscript); err != nil {
		return Result{}, err
	}
	if err := syncFile(tempManifest); err != nil {
		return Result{}, err
	}
	if err := syncDir(tempDir); err != nil {
		return Result{}, err
	}
	if err := validateSourceIdentity(resolvedInput, initialSourceIdentity); err != nil {
		return Result{}, fmt.Errorf("source changed during processing: %w", err)
	}
	if err := audioVerification.ValidateSource(ctx, resolvedInput); err != nil {
		return Result{}, fmt.Errorf("source content changed during processing: %w", err)
	}
	if err := audioVerification.ValidateOutput(ctx, tempVideo); err != nil {
		return Result{}, fmt.Errorf("output changed during processing; source kept: %w", err)
	}
	if err := os.Rename(tempDir, finalDir); err != nil {
		return Result{}, fmt.Errorf("publish processed recording: %w", err)
	}
	published = true
	if err := syncDir(p.Config.OutputDir); err != nil {
		return Result{}, err
	}
	if options.DeleteSource {
		if err := p.removePublishedSource(ctx, finalDir, finalVideo, finalTranscript, manifestValue); err != nil {
			return Result{}, fmt.Errorf("processed outputs published but source kept: %w", err)
		}
	}
	return Result{
		SourcePath:        resolvedInput,
		FinalDir:          finalDir,
		VideoPath:         finalVideo,
		TranscriptPath:    finalTranscript,
		ManifestPath:      finalManifest,
		SourceBytes:       sourceProbe.SizeBytes(),
		OutputBytes:       outputProbe.SizeBytes(),
		ASR:               asrResult,
		Compression:       compression,
		AudioVerification: audioVerification,
		Options:           options,
		CompletedAt:       completedAt,
	}, nil
}

func (p Pipeline) processingDir(inputPath string) string {
	digest := sha256.Sum256([]byte(inputPath))
	return filepath.Join(p.Config.OutputDir, fmt.Sprintf(".processing-%x", digest[:8]))
}

func (p Pipeline) ensureCompression(
	ctx context.Context,
	inputPath string,
	tempDir string,
	videoPath string,
	checkpointPath string,
	sourceIdentity media.FileIdentity,
	sourceProbe media.Probe,
	options policy.Options,
) (Compression, media.Probe, media.AudioVerification, error) {
	settings := p.compressionSettings()
	if checkpoint, ok := p.validCompressionCheckpoint(ctx, checkpointPath, videoPath, inputPath, sourceIdentity, sourceProbe, options, settings); ok {
		if checkpoint.Compression.EdgeTrim != nil {
			if err := p.verifyVideoPlayback(ctx, inputPath, videoPath, sourceProbe, checkpoint.OutputProbe, checkpoint.Compression.EdgeTrim); err != nil {
				err = errors.Join(err, os.Remove(checkpointPath))
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("verify compressed video before publication; source kept: %w", err)
			}
		}
		return checkpoint.Compression, checkpoint.OutputProbe, checkpoint.AudioVerification, nil
	}
	if err := os.RemoveAll(tempDir); err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("reset stale processing directory: %w", err)
	}
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("recreate processing directory: %w", err)
	}

	// Optional edge analysis must not consume the existing compression budget.
	timeout := compressionTimeout(sourceProbe.DurationSeconds())
	edge, err := p.planOptionalTrim(ctx, inputPath, sourceProbe, timeout)
	if err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("check recording edges; source kept: %w", err)
	}
	// All encoding, probing and PCM checks share one deadline across attempts.
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	compression, outputProbe, audioVerification, err := p.compressWithOptionalTrim(attemptCtx, inputPath, videoPath, sourceIdentity, sourceProbe, options, edge)
	if err != nil {
		if errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("compression exceeded %s safety timeout: %w", timeout, err)
		}
		return Compression{}, media.Probe{}, media.AudioVerification{}, err
	}
	checkpoint := compressionCheckpoint{
		Version:           compressionCheckpointVersion,
		SourcePath:        inputPath,
		SourceIdentity:    sourceIdentity,
		SourceProbe:       sourceProbe,
		OutputProbe:       outputProbe,
		Compression:       compression,
		AudioVerification: audioVerification,
		Options:           options,
		Settings:          settings,
	}
	if err := syncFile(videoPath); err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, err
	}
	if err := writeJSON(checkpointPath, checkpoint); err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("write compression checkpoint: %w", err)
	}
	if err := syncFile(checkpointPath); err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, err
	}
	if err := syncDir(tempDir); err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, err
	}
	return compression, outputProbe, audioVerification, nil
}

func (p Pipeline) planOptionalTrim(ctx context.Context, inputPath string, source media.Probe, timeout time.Duration) (*media.EdgeRange, error) {
	if p.DetectEdgeRange == nil {
		return nil, nil
	}
	edgeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	edge, err := p.DetectEdgeRange(edgeCtx, p.Config.FFmpegCommand, inputPath, source, p.Config.OutputFPS)
	if parentErr := ctx.Err(); parentErr != nil {
		return nil, parentErr
	}
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(edgeCtx.Err(), context.DeadlineExceeded) {
		return nil, nil
	}
	if err != nil || !edge.Trimmed() {
		return nil, err
	}
	return &edge, nil
}

func (p Pipeline) compressWithOptionalTrim(ctx context.Context, inputPath, videoPath string, identity media.FileIdentity, source media.Probe, options policy.Options, edge *media.EdgeRange) (Compression, media.Probe, media.AudioVerification, error) {
	compression, output, verification, err := p.compressAttempts(ctx, inputPath, videoPath, identity, source, options, edge)
	if edge == nil {
		return compression, output, verification, err
	}
	if err == nil {
		err = p.verifyVideoPlayback(ctx, inputPath, videoPath, source, output, edge)
	}
	if err == nil {
		return compression, output, verification, nil
	}
	trimFailure := fmt.Errorf("trimmed output rejected: %w", err)
	if err := ctx.Err(); err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, errors.Join(trimFailure, err)
	}
	// Retry the ordinary fully verified path only while the original is still
	// exactly the one the edge proof read.
	if err := validateSourceIdentity(inputPath, identity); err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("cannot retry with the full recording; source kept: %w", err)
	}
	digest, err := media.FileSHA256(ctx, inputPath)
	if err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("could not check source before encoding without trim: %w", err)
	}
	if digest != edge.SourceSHA256 {
		return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("source changed after verifying recording edges; source kept")
	}
	compression, output, verification, err = p.compressAttempts(ctx, inputPath, videoPath, identity, source, options, nil)
	if err != nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, errors.Join(trimFailure, err)
	}
	compression.EdgeTrimFallback = trimFailure.Error()
	return compression, output, verification, nil
}

// audioBitrates starts at the configured target, then only raises it to known
// AAC targets. A saved proof never authorizes an arbitrary bitrate.
func audioBitrates(initial int) []int {
	rates := []int{initial}
	for _, rate := range []int{128, 160, 192, 256, 320} {
		if rate > initial {
			rates = append(rates, rate)
		}
	}
	return rates
}

func allowedAudioBitrate(initial, actual int) bool {
	if initial < 32 || initial > 320 {
		return false
	}
	for _, rate := range audioBitrates(initial) {
		if actual == rate {
			return true
		}
	}
	return false
}

func (p Pipeline) compressAttempts(ctx context.Context, inputPath, videoPath string, identity media.FileIdentity, source media.Probe, options policy.Options, edge *media.EdgeRange) (Compression, media.Probe, media.AudioVerification, error) {
	if p.VerifyAudio == nil {
		return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("audio verifier is unavailable; source must be kept")
	}
	var failed []CompressionAttempt
	var lastErr error
	for _, rate := range audioBitrates(p.Config.AudioBitrateKbps) {
		settings := EncodeSettings{AudioBitrateKbps: rate, EdgeTrim: edge}
		for mode := 0; mode < 2; mode++ {
			if err := ctx.Err(); err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, err
			}
			if err := validateSourceIdentity(inputPath, identity); err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("source changed during processing: %w", err)
			}
			compression, err := p.Compressor.Compress(ctx, inputPath, videoPath, source, options, settings)
			if err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, err
			}
			if err := ctx.Err(); err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, err
			}
			expectedTracks := source.AudioCount()
			if options.AudioMode == policy.AudioMerge {
				expectedTracks = 1
			}
			if compression.AudioBitrateKbps != rate || compression.AudioMode != options.AudioMode || compression.SourceAudioTracks != source.AudioCount() || compression.OutputAudioTracks != expectedTracks ||
				!reflect.DeepEqual(compression.EdgeTrim, edge) ||
				(compression.VideoMode != "copy" && compression.VideoMode != "transcode") || ((settings.ForceVideoTranscode || edge != nil) && compression.VideoMode != "transcode") {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("compressor returned unexpected encoding settings; source kept")
			}
			output, err := p.Probe(ctx, p.Config.FFprobeCommand, videoPath)
			if err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("probe compressed output: %w", err)
			}
			sizeErr := media.ValidateSizeLimit(source, output, p.Config.MaxOutputSizePercent)
			if sizeErr != nil && (compression.VideoMode != "copy" || source.SizeBytes() <= 0 || output.SizeBytes() <= 0) {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("validate compressed output: %w", sizeErr)
			}
			if err := media.ValidateCompressedRange(source, output, p.Config.OutputWidth, p.Config.OutputHeight, p.Config.OutputFPS, rate, compression.OutputAudioTracks, edge); err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("validate compressed output: %w", err)
			}
			var verification media.AudioVerification
			merge := options.AudioMode == policy.AudioMerge
			if edge == nil {
				verification, err = p.VerifyAudio(ctx, p.Config.FFmpegCommand, inputPath, videoPath, source, output, merge)
			} else {
				verification, err = media.VerifyAudioRange(ctx, p.Config.FFmpegCommand, inputPath, videoPath, source, output, merge, *edge)
			}
			if contextErr := ctx.Err(); contextErr != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, contextErr
			}
			if err != nil {
				var qualityError *media.AudioQualityError
				if !errors.As(err, &qualityError) || (qualityError.Metric != "correlation" && qualityError.Metric != "energy") {
					return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("audio preservation failed; source kept: %w", err)
				}
				lastErr = err
				failed = append(failed, CompressionAttempt{rate, compression.VideoMode, err.Error()})
				break
			}
			if verification.SourceTracks != source.AudioCount() || verification.OutputTracks != output.AudioCount() || verification.Merge != (options.AudioMode == policy.AudioMerge) {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("audio verification does not cover the selected tracks; source kept")
			}
			if err := verification.ValidateRange(edgeRangeValue(edge)); err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("invalid audio verification range; source kept: %w", err)
			}
			if err := verification.ValidateOutput(ctx, videoPath); err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("invalid audio verification; source kept: %w", err)
			}
			if err := validateSourceIdentity(inputPath, identity); err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("source changed during processing: %w", err)
			}
			if err := verification.ValidateSource(ctx, inputPath); err != nil {
				return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("invalid source audio verification; source kept: %w", err)
			}
			// The video fallback keeps this AAC target. Verify the sound before
			// spending time on video encoding, then verify the new file again.
			if sizeErr != nil {
				failed = append(failed, CompressionAttempt{rate, compression.VideoMode, sizeErr.Error()})
				settings.ForceVideoTranscode = true
				continue
			}
			compression.FailedAttempts = failed
			return compression, output, verification, nil
		}
	}
	trace := make([]string, 0, len(failed))
	for _, attempt := range failed {
		trace = append(trace, fmt.Sprintf("%dk/%s: %s", attempt.AudioBitrateKbps, attempt.VideoMode, attempt.Error))
	}
	return Compression{}, media.Probe{}, media.AudioVerification{}, fmt.Errorf("audio preservation failed after %d bounded attempts; source kept; attempt trace [%s]: %w", len(failed), strings.Join(trace, "; "), lastErr)
}

func (p Pipeline) validCompressionCheckpoint(
	ctx context.Context,
	checkpointPath string,
	videoPath string,
	inputPath string,
	sourceIdentity media.FileIdentity,
	sourceProbe media.Probe,
	options policy.Options,
	settings compressionSettings,
) (compressionCheckpoint, bool) {
	payload, err := os.ReadFile(checkpointPath)
	if err != nil {
		return compressionCheckpoint{}, false
	}
	var checkpoint compressionCheckpoint
	if json.Unmarshal(payload, &checkpoint) != nil {
		return compressionCheckpoint{}, false
	}
	legacy := checkpoint.Version == legacyCheckpointVersion
	edge := checkpoint.Compression.EdgeTrim
	if (checkpoint.Version != compressionCheckpointVersion && !legacy) ||
		(edge != nil && (legacy || checkpoint.Compression.VideoMode != "transcode")) ||
		checkpoint.SourcePath != inputPath ||
		checkpoint.SourceIdentity != sourceIdentity ||
		!sourceProbe.MatchesStored(checkpoint.SourceProbe, legacy) ||
		checkpoint.Options.AudioMode != options.AudioMode ||
		checkpoint.Settings != settings {
		return compressionCheckpoint{}, false
	}
	expectedAudioTracks := sourceProbe.AudioCount()
	if options.AudioMode == policy.AudioMerge {
		expectedAudioTracks = 1
	}
	if checkpoint.Compression.AudioMode != options.AudioMode ||
		checkpoint.Compression.SourceAudioTracks != sourceProbe.AudioCount() ||
		checkpoint.Compression.OutputAudioTracks != expectedAudioTracks ||
		!allowedAudioBitrate(settings.AudioBitrateKbps, checkpoint.Compression.AudioBitrateKbps) {
		return compressionCheckpoint{}, false
	}
	if checkpoint.AudioVerification.SourceTracks != sourceProbe.AudioCount() || checkpoint.AudioVerification.OutputTracks != expectedAudioTracks || checkpoint.AudioVerification.Merge != (options.AudioMode == policy.AudioMerge) {
		return compressionCheckpoint{}, false
	}
	actualOutput, err := p.Probe(ctx, p.Config.FFprobeCommand, videoPath)
	if err != nil || !actualOutput.MatchesStored(checkpoint.OutputProbe, legacy) {
		return compressionCheckpoint{}, false
	}
	if err := media.ValidateCompressedRange(sourceProbe, actualOutput, p.Config.OutputWidth, p.Config.OutputHeight, p.Config.OutputFPS, checkpoint.Compression.AudioBitrateKbps, checkpoint.Compression.OutputAudioTracks, edge); err != nil {
		return compressionCheckpoint{}, false
	}
	if err := media.ValidateSizeLimit(sourceProbe, actualOutput, p.Config.MaxOutputSizePercent); err != nil {
		return compressionCheckpoint{}, false
	}
	if err := checkpoint.AudioVerification.ValidateRange(edgeRangeValue(edge)); err != nil {
		return compressionCheckpoint{}, false
	}
	if err := checkpoint.AudioVerification.ValidateOutput(ctx, videoPath); err != nil {
		return compressionCheckpoint{}, false
	}
	if err := checkpoint.AudioVerification.ValidateSource(ctx, inputPath); err != nil {
		return compressionCheckpoint{}, false
	}
	checkpoint.OutputProbe = actualOutput
	return checkpoint, true
}

func edgeRangeValue(edge *media.EdgeRange) media.EdgeRange {
	if edge == nil {
		return media.EdgeRange{}
	}
	return *edge
}

func (p Pipeline) compressionSettings() compressionSettings {
	return compressionSettings{
		OutputWidth:          p.Config.OutputWidth,
		OutputHeight:         p.Config.OutputHeight,
		OutputFPS:            p.Config.OutputFPS,
		MaxOutputSizePercent: p.Config.MaxOutputSizePercent,
		AudioBitrateKbps:     p.Config.AudioBitrateKbps,
	}
}

func compressionTimeout(durationSeconds float64) time.Duration {
	// Offline HEVC conversion and complete PCM verification share this budget.
	// Requiring their combined throughput to exceed 4x rejects valid Retina
	// recordings on a busy Mac before the verification stage can finish.
	return stageTimeout(durationSeconds, 2, minimumCompressionTimeout)
}

func transcriptionTimeout(durationSeconds float64) time.Duration {
	return stageTimeout(durationSeconds, 5, minimumTranscriptionTimeout)
}

func transcribeWithTimeout(ctx context.Context, transcribe func(context.Context, string, string) (asr.Result, error), input, workDir string, durationSeconds float64) (asr.Result, error) {
	timeout := transcriptionTimeout(durationSeconds)
	asrCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := transcribe(asrCtx, input, workDir)
	if errors.Is(asrCtx.Err(), context.DeadlineExceeded) {
		return asr.Result{}, fmt.Errorf("transcribe exceeded %s safety timeout: %w", timeout, errors.Join(err, asrCtx.Err()))
	}
	if err != nil {
		return asr.Result{}, fmt.Errorf("transcribe: %w", err)
	}
	return result, nil
}

func stageTimeout(durationSeconds, realtimeDivisor float64, minimum time.Duration) time.Duration {
	if durationSeconds <= 0 {
		return minimum
	}
	timeout := time.Duration(durationSeconds / realtimeDivisor * float64(time.Second))
	if timeout < minimum {
		return minimum
	}
	return timeout
}

func (p Pipeline) verifyVideoPlayback(ctx context.Context, sourcePath, videoPath string, source, output media.Probe, edge *media.EdgeRange) error {
	if p.VerifyVideo == nil {
		return fmt.Errorf("video playback verifier unavailable")
	}
	decodeCtx, cancel := context.WithTimeout(ctx, compressionTimeout(output.DurationSeconds()))
	defer cancel()
	if edge != nil {
		return media.VerifyVideoPlaybackRange(decodeCtx, p.Config.FFmpegCommand, sourcePath, videoPath, source, output, p.Config.OutputFPS, edge)
	}
	return p.VerifyVideo(decodeCtx, p.Config.FFmpegCommand, sourcePath, videoPath, source, output)
}

// VerifyPublishedCompression reopens the durable published files without
// touching the staging input. The manifest must bind them to the queued copy.
func (p Pipeline) VerifyPublishedCompression(ctx context.Context, inputPath, finalDir string, options policy.Options, expectedSource media.FileIdentity) (Result, error) {
	inputPath, err := p.resolveInputPath(inputPath)
	if err != nil {
		return Result{}, err
	}
	videoPath := filepath.Join(finalDir, "recording.mp4")
	transcriptPath := filepath.Join(finalDir, "transcript.md")
	manifestPath := filepath.Join(finalDir, "manifest.json")
	saved, output, err := p.readPublishedCompression(ctx, inputPath, finalDir, videoPath, transcriptPath, manifestPath, options)
	if err != nil {
		return Result{}, err
	}
	if saved.SourceIdentity != expectedSource {
		return Result{}, fmt.Errorf("published result belongs to a different source identity")
	}
	if err := p.validateCompressedProbe(saved, saved.SourceProbe, output); err != nil {
		return Result{}, err
	}
	if err := p.verifyVideoPlayback(ctx, "", videoPath, saved.SourceProbe, output, saved.Compression.EdgeTrim); err != nil {
		return Result{}, err
	}
	if err := saved.AudioVerification.ValidateOutput(ctx, videoPath); err != nil {
		return Result{}, err
	}
	if err := validateTranscript(transcriptPath, filepath.Base(finalDir), saved.ASR); err != nil {
		return Result{}, err
	}
	for _, path := range []string{videoPath, transcriptPath, manifestPath} {
		if err := syncFile(path); err != nil {
			return Result{}, err
		}
	}
	for _, path := range []string{finalDir, p.Config.OutputDir} {
		if err := syncDir(path); err != nil {
			return Result{}, err
		}
	}
	return resultFromManifest(inputPath, finalDir, videoPath, transcriptPath, manifestPath, saved, output), nil
}

func (p Pipeline) readPublishedCompression(ctx context.Context, inputPath, finalDir, videoPath, transcriptPath, manifestPath string, options policy.Options) (manifest, media.Probe, error) {
	payload, err := os.ReadFile(manifestPath)
	if err != nil {
		return manifest{}, media.Probe{}, fmt.Errorf("final directory already exists without readable manifest: %w", err)
	}
	var saved manifest
	if err := json.Unmarshal(payload, &saved); err != nil {
		return manifest{}, media.Probe{}, fmt.Errorf("decode existing manifest: %w", err)
	}
	legacy := saved.Version == legacyManifestVersion
	if saved.Version != manifestVersion && !legacy {
		return manifest{}, media.Probe{}, fmt.Errorf("existing manifest version is %d, want %d or %d", saved.Version, legacyManifestVersion, manifestVersion)
	}
	if saved.SourcePath != inputPath {
		return manifest{}, media.Probe{}, fmt.Errorf("final directory belongs to different source %s", saved.SourcePath)
	}
	if saved.Options != options {
		return manifest{}, media.Probe{}, fmt.Errorf("existing result belongs to different processing options")
	}
	expectedAudioTracks := saved.SourceProbe.AudioCount()
	if options.AudioMode == policy.AudioMerge {
		expectedAudioTracks = 1
	}
	if saved.Compression.AudioMode != options.AudioMode ||
		saved.Compression.SourceAudioTracks != saved.SourceProbe.AudioCount() ||
		saved.Compression.OutputAudioTracks != expectedAudioTracks ||
		!allowedAudioBitrate(p.Config.AudioBitrateKbps, saved.Compression.AudioBitrateKbps) {
		return manifest{}, media.Probe{}, fmt.Errorf("existing compression settings are invalid")
	}
	edge := saved.Compression.EdgeTrim
	if edge != nil && (legacy || saved.Compression.VideoMode != "transcode" || saved.VideoPlaybackSHA256 == "" || saved.VideoPlaybackSHA256 != saved.AudioVerification.OutputSHA256) {
		return manifest{}, media.Probe{}, fmt.Errorf("existing trimmed video has no matching playback proof")
	}
	if err := validateTranscript(transcriptPath, filepath.Base(finalDir), saved.ASR); err != nil {
		return manifest{}, media.Probe{}, err
	}
	if err := saved.ASR.ValidateLanguage(p.Config.TranscriptionLanguage); err != nil {
		return manifest{}, media.Probe{}, fmt.Errorf("validate published ASR language; source kept: %w", err)
	}
	currentOutput, err := p.Probe(ctx, p.Config.FFprobeCommand, videoPath)
	if err != nil {
		return manifest{}, media.Probe{}, fmt.Errorf("probe existing compressed output: %w", err)
	}
	if !currentOutput.MatchesStored(saved.OutputProbe, legacy) {
		return manifest{}, media.Probe{}, fmt.Errorf("existing output media probe differs from its manifest")
	}
	if saved.AudioVerification.SourceTracks != saved.SourceProbe.AudioCount() || saved.AudioVerification.OutputTracks != currentOutput.AudioCount() || saved.AudioVerification.Merge != (options.AudioMode == policy.AudioMerge) {
		return manifest{}, media.Probe{}, fmt.Errorf("existing audio verification does not cover the selected tracks; source kept")
	}
	if err := saved.AudioVerification.ValidateRange(edgeRangeValue(edge)); err != nil {
		return manifest{}, media.Probe{}, fmt.Errorf("existing output lacks valid audio range proof; source kept: %w", err)
	}
	if err := saved.AudioVerification.ValidateOutput(ctx, videoPath); err != nil {
		return manifest{}, media.Probe{}, fmt.Errorf("existing output lacks valid audio preservation proof; source kept: %w", err)
	}

	return saved, currentOutput, nil
}

func (p Pipeline) validateCompressedProbe(saved manifest, source, output media.Probe) error {
	if err := media.ValidateCompressedRange(source, output, p.Config.OutputWidth, p.Config.OutputHeight, p.Config.OutputFPS, saved.Compression.AudioBitrateKbps, saved.Compression.OutputAudioTracks, saved.Compression.EdgeTrim); err != nil {
		return fmt.Errorf("validate existing compressed output: %w", err)
	}
	if err := media.ValidateSizeLimit(source, output, p.Config.MaxOutputSizePercent); err != nil {
		return fmt.Errorf("validate existing compressed output: %w", err)
	}
	return nil
}

func (p Pipeline) finishExisting(ctx context.Context, inputPath, finalDir, videoPath, transcriptPath, manifestPath string, options policy.Options, expectedSource *media.FileIdentity) (Result, error) {
	saved, currentOutput, err := p.readPublishedCompression(ctx, inputPath, finalDir, videoPath, transcriptPath, manifestPath, options)
	if err != nil {
		return Result{}, err
	}
	if expectedSource != nil && saved.SourceIdentity != *expectedSource {
		return Result{}, fmt.Errorf("published result belongs to a different source identity")
	}
	currentIdentity, identityErr := media.InspectFileIdentity(inputPath)
	if errors.Is(identityErr, os.ErrNotExist) {
		if !options.DeleteSource {
			return Result{}, fmt.Errorf("source is unavailable for a keep-source result: %w", identityErr)
		}
		if err := p.validateCompressedProbe(saved, saved.SourceProbe, currentOutput); err != nil {
			return Result{}, err
		}
		if saved.VideoPlaybackSHA256 == "" || saved.VideoPlaybackSHA256 != saved.AudioVerification.OutputSHA256 {
			return Result{}, fmt.Errorf("source is absent and published video has no matching playback proof")
		}
		return resultFromManifest(inputPath, finalDir, videoPath, transcriptPath, manifestPath, saved, currentOutput), nil
	}
	if identityErr != nil {
		return Result{}, identityErr
	}
	if currentIdentity != saved.SourceIdentity {
		return Result{}, fmt.Errorf("source identity changed since the published result")
	}
	currentSource, err := p.Probe(ctx, p.Config.FFprobeCommand, inputPath)
	if err != nil {
		return Result{}, fmt.Errorf("probe source before retry deletion: %w", err)
	}
	if err := p.validateCompressedProbe(saved, currentSource, currentOutput); err != nil {
		return Result{}, err
	}
	if options.DeleteSource {
		if err := p.verifyVideoPlayback(ctx, inputPath, videoPath, currentSource, currentOutput, saved.Compression.EdgeTrim); err != nil {
			return Result{}, fmt.Errorf("verify published video; source kept: %w", err)
		}
		if saved.VideoPlaybackSHA256 != saved.AudioVerification.OutputSHA256 {
			if err := saved.AudioVerification.ValidateOutput(ctx, videoPath); err != nil {
				return Result{}, fmt.Errorf("compressed output changed before committing playback proof: %w", err)
			}
			saved.VideoPlaybackSHA256 = saved.AudioVerification.OutputSHA256
			if err := replacePublishedManifest(manifestPath, saved); err != nil {
				return Result{}, fmt.Errorf("persist video playback proof before deleting source: %w", err)
			}
		}
		if err := syncDir(finalDir); err != nil {
			return Result{}, err
		}
		if err := syncDir(p.Config.OutputDir); err != nil {
			return Result{}, err
		}
		if err := p.removePublishedSource(ctx, finalDir, videoPath, transcriptPath, saved); err != nil {
			return Result{}, fmt.Errorf("delete source after existing output validation: %w", err)
		}
	}
	return resultFromManifest(inputPath, finalDir, videoPath, transcriptPath, manifestPath, saved, currentOutput), nil
}

func (p Pipeline) removePublishedSource(ctx context.Context, finalDir, videoPath, transcriptPath string, saved manifest) error {
	if err := saved.AudioVerification.ValidateSource(ctx, saved.SourcePath); err != nil {
		return fmt.Errorf("source content changed since audio verification: %w", err)
	}
	// This proof binds the whole video file, including its non-audio bytes.
	if err := saved.AudioVerification.ValidateOutput(ctx, videoPath); err != nil {
		return fmt.Errorf("compressed output changed before deletion: %w", err)
	}
	if err := validateTranscript(transcriptPath, filepath.Base(finalDir), saved.ASR); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return removeSourceIfUnchanged(saved.SourcePath, saved.SourceIdentity, p.Remove)
}

func resultFromManifest(inputPath, finalDir, videoPath, transcriptPath, manifestPath string, saved manifest, output media.Probe) Result {
	return Result{
		SourcePath:        inputPath,
		FinalDir:          finalDir,
		VideoPath:         videoPath,
		TranscriptPath:    transcriptPath,
		ManifestPath:      manifestPath,
		SourceBytes:       saved.SourceProbe.SizeBytes(),
		OutputBytes:       output.SizeBytes(),
		ASR:               saved.ASR,
		Compression:       saved.Compression,
		AudioVerification: saved.AudioVerification,
		Options:           saved.Options,
		CompletedAt:       saved.CompletedAt,
	}
}

func validateSourceIdentity(path string, expected media.FileIdentity) error {
	actual, err := media.InspectFileIdentity(path)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("source identity changed")
	}
	return nil
}

func removeSourceIfUnchanged(path string, expected media.FileIdentity, remove RemoveFunc) error {
	if err := validateSourceIdentity(path, expected); err != nil {
		return fmt.Errorf("refuse to delete source: %w", err)
	}
	return remove(path)
}

func (p Pipeline) resolveInputPath(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve input path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("resolve input symlinks: %w", err)
		}
		resolvedParent, parentErr := filepath.EvalSymlinks(filepath.Dir(absPath))
		if parentErr != nil {
			return "", fmt.Errorf("resolve missing input parent: %w", parentErr)
		}
		resolved = filepath.Join(resolvedParent, filepath.Base(absPath))
	}
	allowed, err := filepath.EvalSymlinks(p.Config.AllowedInputDir)
	if err != nil {
		return "", fmt.Errorf("resolve allowed input directory: %w", err)
	}
	relative, err := filepath.Rel(allowed, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("input %s is outside allowed directory %s", resolved, allowed)
	}
	switch strings.ToLower(filepath.Ext(resolved)) {
	case ".mp4", ".mov", ".mkv":
	default:
		return "", fmt.Errorf("unsupported recording extension %q", filepath.Ext(resolved))
	}
	return resolved, nil
}

func writeTranscript(path, title string, result asr.Result) error {
	payload, err := transcriptPayload(title, result)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		return fmt.Errorf("write transcript: %w", err)
	}
	return nil
}

func validateTranscript(path, title string, result asr.Result) error {
	want, err := transcriptPayload(title, result)
	if err != nil {
		return err
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read existing transcript: %w", err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("existing transcript differs from its manifest")
	}
	return nil
}

func transcriptPayload(title string, result asr.Result) ([]byte, error) {
	text := strings.TrimSpace(result.Text)
	if !result.SpeechDetected {
		text = "_Речь не обнаружена._"
	} else if text == "" {
		return nil, fmt.Errorf("ASR reported speech but returned an empty transcript")
	}
	return []byte(transcriptHeader(title) + text + "\n"), nil
}

func transcriptHeader(title string) string {
	return "# Расшифровка: " + title + "\n\n"
}

func writeJSON(path string, value any) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode JSON: %w", err)
	}
	payload = append(payload, '\n')
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		return fmt.Errorf("write JSON: %w", err)
	}
	return nil
}

func replacePublishedManifest(path string, value manifest) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".manifest-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		_ = file.Close()
		return err
	}
	syncErr := file.Sync()
	if err := errors.Join(syncErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func syncFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s for sync: %w", path, err)
	}
	defer file.Close()
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", path, err)
	}
	return nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open directory %s for sync: %w", path, err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync directory %s: %w", path, err)
	}
	return nil
}

func compact(value []byte) string {
	text := strings.TrimSpace(strings.ReplaceAll(string(value), "\n", " "))
	if len(text) > 1000 {
		return text[len(text)-1000:]
	}
	return text
}
