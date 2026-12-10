package media

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"github.com/chupakobra6/obs-interview-pipeline/internal/process"
)

type Stream struct {
	Index        int    `json:"index"`
	CodecName    string `json:"codec_name"`
	CodecType    string `json:"codec_type"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	AvgFrameRate string `json:"avg_frame_rate,omitempty"`
	BitRate      string `json:"bit_rate,omitempty"`
	Channels     int    `json:"channels,omitempty"`
	Duration     string `json:"duration,omitempty"`
	StartTime    string `json:"start_time,omitempty"`
}

type Format struct {
	Duration  string `json:"duration"`
	Size      string `json:"size"`
	StartTime string `json:"start_time,omitempty"`
}

type Chapter struct {
	ID int64 `json:"id"`
}

type Probe struct {
	Streams  []Stream  `json:"streams"`
	Format   Format    `json:"format"`
	Chapters []Chapter `json:"chapters,omitempty"`
}

func Inspect(ctx context.Context, ffprobeCommand, path string) (Probe, error) {
	args := []string{
		"-v", "error",
		"-show_entries", "format=duration,size,start_time:stream=index,codec_type,codec_name,width,height,avg_frame_rate,bit_rate,channels,duration,start_time:chapter=id",
		"-of", "json",
		path,
	}
	output, err := process.CombinedOutput(exec.CommandContext(ctx, ffprobeCommand, args...))
	if err != nil {
		return Probe{}, fmt.Errorf("ffprobe %s: %w: %s", path, err, strings.TrimSpace(string(output)))
	}
	var result Probe
	if err := json.Unmarshal(output, &result); err != nil {
		return Probe{}, fmt.Errorf("decode ffprobe output: %w", err)
	}
	if len(result.Streams) == 0 {
		return Probe{}, fmt.Errorf("ffprobe found no streams in %s", path)
	}
	return result, nil
}

func (p Probe) Video() (Stream, bool) {
	for _, stream := range p.Streams {
		if stream.CodecType == "video" {
			return stream, true
		}
	}
	return Stream{}, false
}

func (p Probe) AudioCount() int {
	return len(p.Audios())
}

func (p Probe) Audios() []Stream {
	audios := make([]Stream, 0)
	for _, stream := range p.Streams {
		if stream.CodecType == "audio" {
			audios = append(audios, stream)
		}
	}
	return audios
}

func (p Probe) Audio() (Stream, bool) {
	for _, stream := range p.Streams {
		if stream.CodecType == "audio" {
			return stream, true
		}
	}
	return Stream{}, false
}

func (p Probe) DurationSeconds() float64 {
	value, _ := strconv.ParseFloat(p.Format.Duration, 64)
	return value
}

func (p Probe) SizeBytes() int64 {
	value, _ := strconv.ParseInt(p.Format.Size, 10, 64)
	return value
}

func FrameRate(value string) float64 {
	parts := strings.Split(value, "/")
	if len(parts) != 2 {
		result, _ := strconv.ParseFloat(value, 64)
		return result
	}
	numerator, _ := strconv.ParseFloat(parts[0], 64)
	denominator, _ := strconv.ParseFloat(parts[1], 64)
	if denominator == 0 {
		return 0
	}
	return numerator / denominator
}

func MatchesFrameRate(video Stream, fps int) bool {
	return math.Abs(FrameRate(video.AvgFrameRate)-float64(fps)) <= 0.02
}

// ValidateCompressed checks streams and duration. Publishing also requires ValidateSizeLimit.
func ValidateCompressed(source, output Probe, width, height, fps, audioBitrateKbps, expectedAudioTracks int) error {
	video, ok := output.Video()
	if !ok {
		return fmt.Errorf("compressed output has no video stream")
	}
	if video.CodecName != "hevc" {
		return fmt.Errorf("compressed codec is %q, want hevc", video.CodecName)
	}
	if video.Width != width || video.Height != height {
		return fmt.Errorf("compressed dimensions are %dx%d, want %dx%d", video.Width, video.Height, width, height)
	}
	if actual := FrameRate(video.AvgFrameRate); !MatchesFrameRate(video, fps) {
		return fmt.Errorf("compressed frame rate is %.3f, want %d", actual, fps)
	}
	if source.AudioCount() == 0 {
		return fmt.Errorf("source has no audio stream")
	}
	if expectedAudioTracks <= 0 {
		return fmt.Errorf("expected audio stream count must be positive")
	}
	if output.AudioCount() != expectedAudioTracks {
		return fmt.Errorf("compressed audio stream count is %d, want %d", output.AudioCount(), expectedAudioTracks)
	}
	target := audioBitrateKbps * 1000
	maximum := target + target/4
	for index, audio := range output.Audios() {
		if audio.CodecName != "aac" {
			return fmt.Errorf("compressed audio stream %d codec is %q, want aac", index, audio.CodecName)
		}
		bitRate, err := strconv.Atoi(audio.BitRate)
		if err != nil || bitRate <= 0 {
			return fmt.Errorf("compressed audio stream %d bitrate is unavailable", index)
		}
		if bitRate > maximum {
			return fmt.Errorf("compressed audio stream %d bitrate is %d, want no more than approximately %d", index, bitRate, target)
		}
	}
	if err := validateAudioStreamEnds(source.Audios(), output.Audios(), expectedAudioTracks == 1 && source.AudioCount() > 1); err != nil {
		return err
	}
	sourceDuration := source.DurationSeconds()
	outputDuration := output.DurationSeconds()
	tolerance := math.Max(1, sourceDuration*0.01)
	if sourceDuration <= 0 || outputDuration <= 0 || math.Abs(sourceDuration-outputDuration) > tolerance {
		return fmt.Errorf("compressed duration %.3fs differs from source %.3fs", outputDuration, sourceDuration)
	}
	if output.SizeBytes() <= 0 {
		return fmt.Errorf("compressed output is empty")
	}
	return nil
}

// EndSeconds uses stream metadata only. Formats such as MKV can omit
// duration, in which case the full PCM comparison remains the required gate.
func (s Stream) EndSeconds() (float64, bool) {
	duration, durationErr := strconv.ParseFloat(s.Duration, 64)
	start, startErr := strconv.ParseFloat(s.StartTime, 64)
	if durationErr != nil || startErr != nil || duration < 0 || math.IsNaN(duration) || math.IsInf(duration, 0) || math.IsNaN(start) || math.IsInf(start, 0) {
		return 0, false
	}
	end := start + duration
	return end, !math.IsNaN(end) && !math.IsInf(end, 0)
}

func validateAudioStreamEnds(source, output []Stream, merge bool) error {
	const tolerance = 0.150
	if merge {
		longestEnd := 0.0
		for _, audio := range source {
			end, known := audio.EndSeconds()
			if !known {
				return nil
			}
			// The merge filter's first_pts=0 trims negative PTS and pads positive PTS.
			longestEnd = math.Max(longestEnd, end)
		}
		if end, known := output[0].EndSeconds(); known && math.Abs(end-longestEnd) > tolerance+1e-9 {
			return fmt.Errorf("compressed merged audio stream end %.3fs differs from longest source audio end %.3fs (150ms tolerance)", end, longestEnd)
		}
		return nil
	}
	if len(source) != len(output) {
		return fmt.Errorf("cannot map %d source audio streams to %d compressed audio streams", len(source), len(output))
	}
	for index, audio := range source {
		sourceEnd, sourceKnown := audio.EndSeconds()
		outputEnd, outputKnown := output[index].EndSeconds()
		if sourceKnown && outputKnown && math.Abs(outputEnd-sourceEnd) > tolerance+1e-9 {
			return fmt.Errorf("compressed audio stream %d end %.3fs differs from source end %.3fs (150ms tolerance)", index, outputEnd, sourceEnd)
		}
	}
	return nil
}

func ValidateSizeLimit(source, output Probe, maximumPercent int) error {
	if source.SizeBytes() <= 0 || output.SizeBytes() <= 0 {
		return fmt.Errorf("source and output sizes must be positive")
	}
	maximumBytes := source.SizeBytes() * int64(maximumPercent) / 100
	if output.SizeBytes() > maximumBytes {
		return fmt.Errorf("compressed output exceeds %d%% size limit: %d > %d bytes", maximumPercent, output.SizeBytes(), maximumBytes)
	}
	return nil
}
