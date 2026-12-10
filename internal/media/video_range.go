package media

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"time"
)

// MatchesStored compares probes from the same file. Pre-trim manifests and
// checkpoints did not probe the container's origin or its chapters.
func (actual Probe) MatchesStored(stored Probe, legacy bool) bool {
	if len(actual.Chapters) == 0 && len(stored.Chapters) == 0 {
		actual.Chapters, stored.Chapters = nil, nil
	}
	if legacy {
		if stored.Format.StartTime == "" {
			actual.Format.StartTime = ""
		}
		if stored.Chapters == nil {
			actual.Chapters = nil
		}
	}
	return reflect.DeepEqual(actual, stored)
}

// ValidateCompressedRange checks the same compressed-media contract, using
// the retained source timeline instead of the full one when a trim was proved.
// The caller still checks the size limit against the full source's bytes.
func ValidateCompressedRange(source, output Probe, width, height, fps, audioBitrateKbps, expectedAudioTracks int, edge *EdgeRange) error {
	reference, err := retainedSourceProbe(source, edge, fps)
	if err != nil {
		return err
	}
	return ValidateCompressed(reference, output, width, height, fps, audioBitrateKbps, expectedAudioTracks)
}

func VerifyVideoPlaybackRange(ctx context.Context, ffmpeg, sourcePath, outputPath string, source, output Probe, fps int, edge *EdgeRange) error {
	reference, err := retainedSourceProbe(source, edge, fps)
	if err != nil {
		return err
	}
	var expectedFrames int64
	if edge != nil {
		expectedFrames = retainedVideoFrames(*edge)
	}
	return verifyVideoPlayback(ctx, ffmpeg, sourcePath, outputPath, reference, output, expectedFrames)
}

func retainedSourceProbe(source Probe, edge *EdgeRange, fps int) (Probe, error) {
	if edge == nil {
		return source, nil
	}
	origin, err := strconv.ParseFloat(source.Format.StartTime, 64)
	duration := source.DurationSeconds()
	video, hasVideo := source.Video()
	if !edge.Trimmed() || edge.Validate() != nil || !hasVideo || !matchesRangeFrameRate(video, fps, edge.FrameStep) ||
		!positiveFinite(duration) || math.Abs(edge.SourceDuration.Seconds()-duration) > time.Microsecond.Seconds() ||
		err != nil || math.IsNaN(origin) || math.IsInf(origin, 0) || len(source.Chapters) != 0 {
		return Probe{}, fmt.Errorf("invalid retained recording range")
	}
	result := source
	result.Streams = slices.Clone(source.Streams)
	result.Format.Duration = formatSeconds((edge.End - edge.Start).Seconds())
	result.Format.StartTime = "0"
	tailCut := edge.End < edge.SourceDuration
	for index := range result.Streams {
		stream := &result.Streams[index]
		switch stream.CodecType {
		case "video":
			videoDuration := (edge.VideoEnd - edge.Start).Seconds()
			if edge.FrameStep > 1 {
				videoDuration = float64(retainedVideoFrames(*edge)) / float64(fps)
			} else if tailCut {
				videoDuration = edge.Duration().Seconds()
			}
			stream.StartTime = "0"
			stream.Duration = formatSeconds(videoDuration)
		case "audio":
			end, known := stream.EndSeconds()
			stream.StartTime = "0"
			if known {
				end -= origin
				if tailCut {
					end = min(end, edge.End.Seconds())
				}
				stream.Duration = formatSeconds(end - edge.Start.Seconds())
			} else {
				stream.Duration = ""
			}
		}
	}
	return result, nil
}

func matchesRangeFrameRate(video Stream, fps int, frameStep int64) bool {
	if frameStep == 1 {
		return MatchesFrameRate(video, fps)
	}
	return FrameRate(video.AvgFrameRate) == float64(fps)*float64(frameStep)
}

func retainedVideoFrames(edge EdgeRange) int64 {
	// With no tail trim the original fps filter rounds the full end PTS to
	// the nearest output frame; explicit cut boundaries use that exact grid.
	return (edge.EndFrame+edge.FrameStep/2)/edge.FrameStep - edge.StartFrame/edge.FrameStep
}

func formatSeconds(seconds float64) string {
	return strconv.FormatFloat(seconds, 'f', 9, 64)
}
