package media

import (
	"context"
	"fmt"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExtractVisualContextSelectsChangesAndNotStaticCopies(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	root := t.TempDir()
	path := filepath.Join(root, "recording.mp4")
	// Keep the full-screen flash between grid points, then leave a smaller
	// edit on screen. Neither the tiny cursor nor repeating a static image on
	// the periodic checkpoints should trigger any extra picture.
	video := "color=white:size=320x240:rate=30:d=34," +
		"drawbox=x=2:y=2:w=12:h=12:c=black:t=fill:enable='between(t,1,2)'," +
		"drawbox=x=0:y=0:w=320:h=240:c=black:t=fill:enable='between(t,4.1,4.4)'," +
		"drawbox=x=108:y=90:w=52:h=64:c=black:t=fill:enable='gte(t,8)'"
	audioCommand(t, ffmpeg, "-f", "lavfi", "-i", video, "-c:v", "libx264", path)
	probe := audioProbe(t, ffprobe, path)

	for _, interval := range []time.Duration{10 * time.Second, 30 * time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			dir := filepath.Join(root, interval.String())
			timeline, err := ExtractVisualContext(t.Context(), ffmpeg, path, dir, interval, probe)
			if err != nil {
				t.Fatal(err)
			}
			var timestamps []int64
			var reasons []string
			for _, frame := range timeline.Frames {
				timestamps = append(timestamps, frame.TimeMS)
				reasons = append(reasons, frame.Reason)
			}
			if !slices.Equal(timestamps, []int64{0, 4100, 4433, interval.Milliseconds()}) ||
				!slices.Equal(reasons, []string{"first", "change", "change", "periodic"}) ||
				timeline.Frames[1].File != "frame-000002_00-00-04.100.jpg" {
				t.Fatalf("unexpected stills: %+v", timeline)
			}
			if err := VerifyVisualContext(t.Context(), dir, timeline); err != nil {
				t.Fatal(err)
			}
			first, err := os.Open(filepath.Join(dir, timeline.Frames[0].File))
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			picture, err := jpeg.Decode(first)
			if err != nil {
				t.Fatal(err)
			}
			if picture.Bounds().Dx() != 320 || picture.Bounds().Dy() != 240 {
				t.Fatalf("JPEG dimensions changed: %s", picture.Bounds())
			}
			r, _, _, _ := picture.At(100, 100).RGBA()
			if r < 60000 {
				t.Fatalf("JPEG did not preserve the first white frame: r=%d", r)
			}
			if _, err := ExtractVisualContext(t.Context(), ffmpeg, path, dir, interval, probe); err == nil {
				t.Fatal("an existing destination must not be overwritten")
			}
			if err := VerifyVisualContext(t.Context(), dir, timeline); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, timeline.Frames[1].File), []byte("not the saved JPEG"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := VerifyVisualContext(t.Context(), dir, timeline); err == nil {
				t.Fatal("a changed frame was accepted")
			}
		})
	}
}

func TestExtractVisualContextUsesOriginAndRejectsAnEarlyVideoEnd(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	root := t.TempDir()
	path := filepath.Join(root, "offset.mkv")
	audioCommand(t, ffmpeg, "-itsoffset", "2", "-f", "lavfi", "-i", "color=blue:s=64x64:r=30:d=5",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo:d=7", "-map", "0:v", "-map", "1:a", "-c:v", "ffv1",
		"-c:a", "pcm_s16le", "-output_ts_offset", "5", path)
	probe := audioProbe(t, ffprobe, path)
	dir := filepath.Join(root, "stills")
	timeline, err := ExtractVisualContext(t.Context(), ffmpeg, path, dir, 30*time.Second, probe)
	if err != nil {
		t.Fatal(err)
	}
	if probe.Format.StartTime != "5.000000" || len(timeline.Frames) != 1 || timeline.Frames[0].TimeMS != 2_000 {
		t.Fatalf("single static image must begin on the recording clock: %+v; source=%+v", timeline, probe)
	}

	// Deliberately pass the probe of the full file to a shorter, otherwise
	// valid file. FFmpeg reports successful EOF, not a decoder error. Only
	// checking the final JPEG or FFmpeg's exit code would miss this failure.
	short := filepath.Join(root, "prefix.mkv")
	audioCommand(t, ffmpeg, "-i", path, "-t", "6.55", "-c", "copy", short)
	dir = filepath.Join(root, "partial")
	_, err = ExtractVisualContext(t.Context(), ffmpeg, short, dir, 30*time.Second, probe)
	if err == nil || !strings.Contains(err.Error(), "before the expected") {
		t.Fatalf("unexpected early EOF result: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("failed extraction left a result directory: %v", err)
	}
}

func TestExtractVisualContextPreservesOBSSizeAndBT709Color(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	root := t.TempDir()
	path := filepath.Join(root, "recording.mp4")
	audioCommand(t, ffmpeg, "-f", "lavfi", "-i", "color=0xFA1414:s=1512x982:r=30:d=0.2,format=rgb24",
		"-vf", "scale=out_color_matrix=bt709", "-pix_fmt", "yuv420p", "-colorspace", "bt709",
		"-c:v", "libx264", "-qp", "0", path)
	dir := filepath.Join(root, "stills")
	timeline, err := ExtractVisualContext(t.Context(), ffmpeg, path, dir, 10*time.Second, audioProbe(t, ffprobe, path))
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(filepath.Join(dir, timeline.Frames[0].File))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	picture, err := jpeg.Decode(file)
	if err != nil {
		t.Fatal(err)
	}
	if picture.Bounds().Dx() != 1512 || picture.Bounds().Dy() != 982 {
		t.Fatalf("normal OBS screenshot should retain native dimensions: %v", picture.Bounds())
	}
	r, g, b, _ := picture.At(400, 400).RGBA()
	if r>>8 < 242 || g>>8 < 12 || g>>8 > 28 || b>>8 < 12 || b>>8 > 28 {
		t.Fatalf("BT.709 swatch decoded with incorrect JPEG color: RGB=(%d, %d, %d)", r>>8, g>>8, b>>8)
	}
}

func TestExtractVisualContextRejectsAnUndeclaredEnd(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	root := t.TempDir()
	path := filepath.Join(root, "live.mkv")
	audioCommand(t, ffmpeg, "-f", "lavfi", "-i", "color=blue:s=64x64:r=30:d=1", "-c:v", "ffv1", "-live", "1", path)
	dir := filepath.Join(root, "stills")
	_, err := ExtractVisualContext(t.Context(), ffmpeg, path, dir, 30*time.Second, audioProbe(t, ffprobe, path))
	if err == nil || !strings.Contains(err.Error(), "does not declare a recording end") {
		t.Fatalf("an unbounded live container must not prove a complete visual decode: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("failed extraction left a result directory: %v", err)
	}
}

func TestVisualFrameStreamRejectsMissingPayloadAndDecoderDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name       string
		payload    string
		diagnostic string
		want       string
	}{
		{name: "incomplete raw frame", payload: "12345", want: "read visual red chrominance"},
		{name: "premature EOF diagnostic with success exit", payload: "123456", diagnostic: "[warning] File ended prematurely", want: "File ended prematurely"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			command := filepath.Join(root, "ffmpeg")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '[Parsed_showinfo_1 @ 0x0] [info] pts_time:0' '%s' 'out_time_us=200000' 'progress=end' >&2\nprintf 'YUV4MPEG2 W2 H2 C420jpeg\\nFRAME\\n%s'\n", tc.diagnostic, tc.payload)
			if err := os.WriteFile(command, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "stills")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			probe := Probe{Streams: []Stream{{CodecType: "video", Duration: "0.2"}}}
			_, err := ExtractVisualContext(ctx, command, "ignored", dir, 10*time.Second, probe)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("failed extraction left a result directory: %v", err)
			}
		})
	}
}
