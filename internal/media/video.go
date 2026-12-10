package media

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"github.com/chupakobra6/obs-interview-pipeline/internal/process"
)

// VerifyVideoPlayback decodes the output video alone. If the source format
// omits video stream duration, decode its video alone as the reference too.
func VerifyVideoPlayback(ctx context.Context, ffmpeg, sourcePath, outputPath string, source, output Probe) error {
	return verifyVideoPlayback(ctx, ffmpeg, sourcePath, outputPath, source, output, 0)
}

func verifyVideoPlayback(ctx context.Context, ffmpeg, sourcePath, outputPath string, source, output Probe, expectedFrames int64) error {
	sourceVideo, hasSource := source.Video()
	outputVideo, hasOutput := output.Video()
	sourceDuration, _ := strconv.ParseFloat(sourceVideo.Duration, 64)
	outputDuration, _ := strconv.ParseFloat(outputVideo.Duration, 64)
	fps := FrameRate(outputVideo.AvgFrameRate)
	if !hasSource || !hasOutput || !positiveFinite(outputDuration) || !positiveFinite(fps) {
		return fmt.Errorf("video stream timing is unavailable")
	}
	if !positiveFinite(sourceDuration) {
		if sourcePath == "" {
			return fmt.Errorf("source video stream timing is unavailable")
		}
		var err error
		sourceDuration, _, err = decodeVideo(ctx, ffmpeg, sourcePath)
		if err != nil {
			return fmt.Errorf("measure source video duration: %w", err)
		}
	}
	tolerance := max(0.150, 2/fps)
	if math.Abs(sourceDuration-outputDuration) > tolerance {
		return fmt.Errorf("video stream duration differs from source (%.3fs vs %.3fs)", outputDuration, sourceDuration)
	}
	sourceStart, sourceStartKnown := videoStartOffset(source, sourceVideo)
	outputStart, outputStartKnown := videoStartOffset(output, outputVideo)
	if sourceStartKnown && outputStartKnown && math.Abs(sourceStart-outputStart) > tolerance {
		return fmt.Errorf("video start relative to the recording differs from source (%.3fs vs %.3fs)", outputStart, sourceStart)
	}
	decodedDuration, frames, err := decodeVideo(ctx, ffmpeg, outputPath)
	if err != nil {
		return fmt.Errorf("verify compressed video playback: %w", err)
	}
	if expectedFrames > 0 && frames != expectedFrames {
		return fmt.Errorf("decoded %d video frames, want all %d retained source frames", frames, expectedFrames)
	}
	if math.Abs(float64(frames)-outputDuration*fps) > 2 || math.Abs(decodedDuration-outputDuration) > tolerance || math.Abs(decodedDuration-sourceDuration) > tolerance {
		return fmt.Errorf("decoded video ended at %.3fs after %d frames, expected %.3fs with %.0f frames", decodedDuration, frames, outputDuration, outputDuration*fps)
	}
	return nil
}

func positiveFinite(value float64) bool {
	return value > 0 && !math.IsInf(value, 0)
}

func videoStartOffset(probe Probe, video Stream) (float64, bool) {
	start, err := strconv.ParseFloat(video.StartTime, 64)
	if err != nil || math.IsNaN(start) || math.IsInf(start, 0) {
		return 0, false
	}
	first := start
	for _, audio := range probe.Audios() {
		audioStart, err := strconv.ParseFloat(audio.StartTime, 64)
		if err == nil && !math.IsNaN(audioStart) && !math.IsInf(audioStart, 0) {
			first = min(first, audioStart)
		}
	}
	return start - first, true
}

func decodeVideo(ctx context.Context, ffmpeg, path string) (float64, int64, error) {
	// Start the clock at the first video frame, independent of start offsets
	// elsewhere in the source container. Never count audio as video duration.
	command := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-xerror",
		"-err_detect", "explode", "-i", path, "-map", "0:v:0", "-an", "-sn", "-dn",
		"-vf", "setpts=PTS-STARTPTS", "-fps_mode", "passthrough",
		"-nostats", "-stats_period", "60", "-progress", "pipe:1", "-f", "null", "-")
	group, err := process.Prepare(command)
	if err != nil {
		return 0, 0, err
	}
	defer group.Close()
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	report, err := command.Output()
	if command.Process != nil {
		_ = group.Kill()
	}
	if err != nil {
		return 0, 0, fmt.Errorf("decode video: %w: %s", err, strings.TrimSpace(diagnostics.String()))
	}
	if diagnostics.Len() != 0 {
		return 0, 0, fmt.Errorf("decode video: %s", strings.TrimSpace(diagnostics.String()))
	}
	var frames, endMicros int64
	var completed bool
	for line := range strings.SplitSeq(string(report), "\n") {
		switch key, value, _ := strings.Cut(line, "="); key {
		case "frame":
			frames, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		case "out_time_us":
			endMicros, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		case "progress":
			completed = value == "end"
		}
	}
	if !completed || frames <= 0 || endMicros <= 0 {
		return 0, 0, fmt.Errorf("video decoder did not report completed playback")
	}
	return float64(endMicros) / 1e6, frames, nil
}
