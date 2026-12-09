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

// VerifyVideoPlayback decodes the published video rather than trusting its
// container duration (which may describe the longest audio track instead).
func VerifyVideoPlayback(ctx context.Context, ffmpeg, path string, source, output Probe) error {
	sourceVideo, hasSource := source.Video()
	outputVideo, hasOutput := output.Video()
	sourceEnd, sourceEndKnown := sourceVideo.EndSeconds()
	outputEnd, outputEndKnown := outputVideo.EndSeconds()
	sourceDuration, _ := strconv.ParseFloat(sourceVideo.Duration, 64)
	outputDuration, _ := strconv.ParseFloat(outputVideo.Duration, 64)
	fps := FrameRate(outputVideo.AvgFrameRate)
	if !hasSource || !hasOutput || !sourceEndKnown || !outputEndKnown || sourceDuration <= 0 || outputDuration <= 0 || fps <= 0 || math.IsNaN(fps) || math.IsInf(fps, 0) {
		return fmt.Errorf("video stream timing is unavailable")
	}
	tolerance := max(0.150, 2/fps)
	if math.Abs(sourceEnd-outputEnd) > tolerance || math.Abs(sourceDuration-outputDuration) > tolerance {
		return fmt.Errorf("video stream duration differs from source (%.3fs vs %.3fs)", outputDuration, sourceDuration)
	}
	command := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-xerror",
		"-err_detect", "explode", "-i", path, "-map", "0:v:0", "-an", "-sn", "-dn", "-fps_mode", "passthrough",
		"-nostats", "-stats_period", "60", "-progress", "pipe:1", "-f", "null", "-")
	group, err := process.Prepare(command)
	if err != nil {
		return err
	}
	defer group.Close()
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	report, err := command.Output()
	if command.Process != nil {
		_ = group.Kill()
	}
	if err != nil {
		return fmt.Errorf("decode compressed video: %w: %s", err, strings.TrimSpace(diagnostics.String()))
	}
	if diagnostics.Len() != 0 {
		return fmt.Errorf("decode compressed video: %s", strings.TrimSpace(diagnostics.String()))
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
	if !completed || frames <= 0 || math.Abs(float64(frames)-outputDuration*fps) > 2 || math.Abs(float64(endMicros)/1e6-outputEnd) > tolerance {
		return fmt.Errorf("decoded video ended at %.3fs after %d frames, expected %.3fs with %.0f frames", float64(endMicros)/1e6, frames, outputEnd, outputDuration*fps)
	}
	return nil
}
