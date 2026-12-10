package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	visualVersion  = 1
	visualTimeline = "timeline.json"
	visualMaxSide  = 1920
	visualQuality  = 82
)

// VisualTimeline describes stills on the input recording's clock, in order.
// A periodic candidate is saved only when its picture differs meaningfully.
type VisualTimeline struct {
	Version    int           `json:"version"`
	IntervalMS int64         `json:"interval_ms"`
	Frames     []VisualFrame `json:"frames"`
}

type VisualFrame struct {
	TimeMS int64  `json:"time_ms"`
	File   string `json:"file"`
	Reason string `json:"reason"`
	SHA256 string `json:"sha256"`
}

// ExtractVisualContext decodes only video and writes an index and the selected
// JPEGs into a fresh output directory owned by the caller's staging operation.
// On failure the new directory is removed; an existing path is never reused.
func ExtractVisualContext(ctx context.Context, ffmpeg, input, outputDir string, interval time.Duration, source Probe) (VisualTimeline, error) {
	if !visualInterval(interval.Milliseconds()) || interval%time.Millisecond != 0 {
		return VisualTimeline{}, fmt.Errorf("visual interval must be 10s or 30s")
	}
	video, ok := source.Video()
	if !ok {
		return VisualTimeline{}, fmt.Errorf("visual context requires a video stream")
	}
	expectedEnd, ok := visualEnd(source, video)
	if !ok {
		return VisualTimeline{}, fmt.Errorf("visual source does not declare a recording end")
	}
	if err := os.Mkdir(outputDir, 0755); err != nil {
		return VisualTimeline{}, fmt.Errorf("create visual context directory: %w", err)
	}
	completed := false
	defer func() {
		if !completed {
			_ = os.RemoveAll(outputDir)
		}
	}()

	timeline := VisualTimeline{Version: visualVersion, IntervalMS: interval.Milliseconds()}
	var lastSaved *image.YCbCr
	var nextPeriodic time.Duration
	decodedEnd, err := decodeVisualFrames(ctx, ffmpeg, input, video.Index, func(at time.Duration, picture *image.YCbCr) error {
		var reason string
		switch {
		case lastSaved == nil:
			reason = "first"
		case at >= nextPeriodic:
			nextPeriodic = (at/interval + 1) * interval
			reason = visualChange(lastSaved, picture, true)
		default:
			reason = visualChange(lastSaved, picture, false)
		}
		if reason == "" {
			return nil
		}
		if lastSaved == nil {
			nextPeriodic = (at/interval + 1) * interval
		}
		frame := VisualFrame{TimeMS: at.Milliseconds(), File: visualFrameFile(len(timeline.Frames), at.Milliseconds()), Reason: reason}
		var encoded bytes.Buffer
		if err := jpeg.Encode(&encoded, picture, &jpeg.Options{Quality: visualQuality}); err != nil {
			return err
		}
		if err := writeVisualFile(filepath.Join(outputDir, frame.File), encoded.Bytes()); err != nil {
			return err
		}
		frame.SHA256 = fmt.Sprintf("%x", sha256.Sum256(encoded.Bytes()))
		timeline.Frames = append(timeline.Frames, frame)
		if lastSaved == nil {
			lastSaved = image.NewYCbCr(picture.Rect, picture.SubsampleRatio)
		}
		copy(lastSaved.Y, picture.Y)
		copy(lastSaved.Cb, picture.Cb)
		copy(lastSaved.Cr, picture.Cr)
		return nil
	})
	if err != nil {
		return VisualTimeline{}, err
	}
	if err := verifyVisualEnd(video, decodedEnd, expectedEnd); err != nil {
		return VisualTimeline{}, err
	}
	index, err := visualIndex(timeline)
	if err != nil {
		return VisualTimeline{}, err
	}
	if err := writeVisualFile(filepath.Join(outputDir, visualTimeline), index); err != nil {
		return VisualTimeline{}, err
	}
	completed = true
	return timeline, nil
}

// VerifyVisualContext confirms the published bytes and file set are exactly
// those described by the timeline proof. It never follows links in the result.
func VerifyVisualContext(ctx context.Context, dir string, expected VisualTimeline) error {
	index, err := visualIndex(expected)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("visual context is not a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != len(expected.Frames)+1 {
		return fmt.Errorf("visual context file count differs from timeline")
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return fmt.Errorf("visual context entry %s is not a regular file", entry.Name())
		}
	}
	actual, err := os.ReadFile(filepath.Join(dir, visualTimeline))
	if err != nil {
		return err
	}
	if !bytes.Equal(index, actual) {
		return fmt.Errorf("visual timeline differs from the proof")
	}
	for _, frame := range expected.Frames {
		actual, err := FileSHA256(ctx, filepath.Join(dir, frame.File))
		if err != nil {
			return err
		}
		if actual != frame.SHA256 {
			return fmt.Errorf("visual frame %s differs from the proof", frame.File)
		}
	}
	return nil
}

func visualIndex(timeline VisualTimeline) ([]byte, error) {
	if timeline.Version != visualVersion || !visualInterval(timeline.IntervalMS) || len(timeline.Frames) == 0 {
		return nil, fmt.Errorf("invalid visual timeline")
	}
	var previous int64 = -1
	for index, frame := range timeline.Frames {
		digest, err := hex.DecodeString(frame.SHA256)
		isFirst := index == 0 && frame.Reason == "first"
		isChange := index > 0 && (frame.Reason == "change" || frame.Reason == "periodic")
		if frame.TimeMS <= previous || frame.File != visualFrameFile(index, frame.TimeMS) || err != nil || len(digest) != sha256.Size ||
			(!isFirst && !isChange) {
			return nil, fmt.Errorf("invalid visual timeline entry %d", index)
		}
		previous = frame.TimeMS
	}
	index, err := json.Marshal(timeline)
	return append(index, '\n'), err
}

func visualFrameFile(index int, milliseconds int64) string {
	return fmt.Sprintf("frame-%06d_%02d-%02d-%02d.%03d.jpg", index+1,
		milliseconds/3_600_000, milliseconds/60_000%60, milliseconds/1_000%60, milliseconds%1_000)
}

func visualInterval(milliseconds int64) bool {
	return milliseconds == 10_000 || milliseconds == 30_000
}

func writeVisualFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func visualEnd(source Probe, video Stream) (time.Duration, bool) {
	end, endKnown := edgeSeconds(video.Duration)
	origin, originKnown := edgeSeconds(source.Format.StartTime)
	if endKnown {
		start, startKnown := edgeSeconds(video.StartTime)
		if originKnown && startKnown {
			end += start - origin
		}
	} else {
		end, endKnown = edgeSeconds(source.Format.Duration)
		// A nonzero-origin Matroska may report an absolute container end
		// rather than elapsed duration. Use the smaller of those bounds.
		if originKnown && origin > 0 {
			end -= origin
		}
	}
	return end, endKnown && end > 0
}

func verifyVisualEnd(video Stream, decodedEnd, expectedEnd time.Duration) error {
	// Compare to the decoded video end, not the last picture on the 1s grid.
	// FFmpeg may estimate the duration of a final packet without a duration.
	tolerance := 150 * time.Millisecond
	if fps := FrameRate(video.AvgFrameRate); positiveFinite(fps) {
		frameTime := time.Duration(float64(time.Second) / fps)
		if frameTime > 0 {
			tolerance += frameTime
		}
	}
	if decodedEnd < expectedEnd-tolerance {
		return fmt.Errorf("visual decode ended at %.3fs, before the expected %.3fs recording tail", decodedEnd.Seconds(), expectedEnd.Seconds())
	}
	return nil
}

// Different content typically changes many image samples or several adjacent
// tiles. A mouse pointer, blinking caret or minor encoding drift shouldn't.
// Sample each tile at fixed relative coordinates to compare across dimensions.
func visualChange(reference, current *image.YCbCr, periodic bool) string {
	const columns, rows, points = 12, 8, 8
	const total = columns * rows * points * points
	var changed, dense int
	width, height := current.Rect.Dx(), current.Rect.Dy()
	for tileY := range rows {
		for tileX := range columns {
			var tileChanged int
			for sampleY := range points {
				y := (2*(tileY*points+sampleY) + 1) * height / (2 * rows * points)
				for sampleX := range points {
					x := (2*(tileX*points+sampleX) + 1) * width / (2 * columns * points)
					yOffset, cOffset := current.YOffset(x, y), current.COffset(x, y)
					if visualDelta(reference.Y[yOffset], current.Y[yOffset]) >= 22 ||
						visualDelta(reference.Cb[cOffset], current.Cb[cOffset]) >= 22 ||
						visualDelta(reference.Cr[cOffset], current.Cr[cOffset]) >= 22 {
						tileChanged++
					}
				}
			}
			changed += tileChanged
			if tileChanged*2 >= points*points {
				dense++
			}
		}
	}
	if changed*100 >= 14*total || (dense >= 5 && changed*100 >= 5*total) {
		return "change"
	}
	if periodic && (changed*100 >= 4*total || (dense >= 2 && changed*100 >= 2*total)) {
		return "periodic"
	}
	return ""
}

func visualDelta(a, b byte) int {
	return int(max(a, b)) - int(min(a, b))
}

func visualScale() string {
	side := strconv.Itoa(visualMaxSide)
	// Go's JPEG encoder expects full-range YCbCr in the JFIF/BT.601 matrix.
	return "scale='min(iw," + side + ")':'min(ih," + side + ")':force_original_aspect_ratio=decrease:force_divisible_by=2:reset_sar=1:out_range=full:out_color_matrix=bt601"
}
