package media

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestDetectSafeEdgeRange(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	const centerTone = "if(between(t,3,7),0.025*sin(2*PI*440*t),0)"
	const baseVideo = "color=darkgreen:s=64x64:r=10:d=10,drawbox=x=2:y=2:w=4:h=4:c=yellow:t=fill:enable='between(t,3,6.9)'"
	for _, tc := range []struct {
		name      string
		container string
		video     string
		right     string
		offset    string
		audioEnd  string
		start     time.Duration
		end       time.Duration
	}{
		{name: "both edges with static nonblack frames", container: "mkv", video: baseVideo, start: 1900 * time.Millisecond, end: 8100 * time.Millisecond},
		{name: "AAC MP4 with safe edges", container: "mp4", video: baseVideo, start: 1900 * time.Millisecond, end: 8100 * time.Millisecond},
		{name: "quiet right channel on second track", container: "mkv", video: baseVideo, right: "0.00000001*sin(2*PI*870*t)", start: 0, end: 0},
		{name: "visual changes alone protect edges", container: "mkv", video: "color=darkgreen:s=64x64:r=10:d=10,drawbox=x=2:y=2:w=4:h=4:c=yellow:t=fill:enable='between(t,0.8,9.1)'", start: 0, end: 0},
		{name: "unknown leading coverage still allows tail trim", container: "mkv", video: baseVideo, offset: "0.2", audioEnd: "9.8", start: 0, end: 8100 * time.Millisecond},
		{name: "early EOF still allows head trim", container: "mkv", video: baseVideo, audioEnd: "8", start: 1900 * time.Millisecond, end: 10 * time.Second},
		{name: "short track cannot be cut out", container: "mkv", video: baseVideo, audioEnd: "0.8", start: 0, end: 0},
		{name: "preserve interior silence", container: "mkv", video: baseVideo, right: "if(between(t,3,3.8)+between(t,6.2,7),0.1*sin(2*PI*770*t),0)", start: 1900 * time.Millisecond, end: 8100 * time.Millisecond},
		{name: "only leading edge", container: "mkv", video: baseVideo, right: "if(gte(t,4),0.01*sin(2*PI*770*t),0)", start: 1900 * time.Millisecond, end: 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fixture."+tc.container)
			args := []string{"-f", "lavfi", "-i", tc.video, "-f", "lavfi", "-i",
				fmt.Sprintf("aevalsrc='%s|0':s=48000:d=10:c=stereo", centerTone)}
			if tc.offset != "" {
				args = append(args, "-itsoffset", tc.offset)
			}
			right := tc.right
			if right == "" {
				right = "0"
			}
			audioEnd := tc.audioEnd
			if audioEnd == "" {
				audioEnd = "10"
			}
			args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("aevalsrc='0|%s':s=48000:d=%s:c=stereo", right, audioEnd),
				"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0", "-c:v", "libx264", "-pix_fmt", "yuv444p")
			codec := "pcm_f32le"
			if tc.container == "mp4" {
				codec = "aac"
			}
			audioCommand(t, ffmpeg, append(args, "-c:a", codec, path)...)

			source := audioProbe(t, ffprobe, path)
			got, err := DetectSafeEdgeRange(t.Context(), ffmpeg, path, source, 10)
			if err != nil {
				t.Fatal(err)
			}
			if tc.end == 0 {
				if got.Trimmed() {
					t.Fatalf("unknown or meaningful edges must remain: %+v", got)
				}
				return
			}
			if got.Start != tc.start || got.End != tc.end ||
				got.StartFrame != int64(tc.start/(100*time.Millisecond)) || got.EndFrame != int64(tc.end/(100*time.Millisecond)) ||
				got.VideoStart != 0 || got.VideoEnd != 10*time.Second {
				t.Fatalf("unexpected retained original frame interval: %+v", got)
			}
			hash, err := FileSHA256(t.Context(), path)
			if err != nil || hash != got.SourceSHA256 {
				t.Fatalf("range did not bind the analyzed source: digest=%q err=%v", hash, err)
			}
		})
	}
}

func TestDetectSafeEdgeRangeOnlyRepeatsAtEdges(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	path := filepath.Join(t.TempDir(), "picture-only.mkv")
	// The sound is all zero. The nonblack image changes in only four pixels; that
	// change and both one-second margins must survive without swallowing a pause.
	audioCommand(t, ffmpeg, "-f", "lavfi", "-i",
		"color=blue:s=64x64:r=10:d=10,drawbox=x=2:y=2:w=2:h=2:c=red:t=fill:enable='between(t,4,4.9)'",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo:d=10", "-c:v", "ffv1", "-c:a", "pcm_f32le", path)
	got, err := DetectSafeEdgeRange(t.Context(), ffmpeg, path, audioProbe(t, ffprobe, path), 10)
	if err != nil || got.Start != 3*time.Second || got.End != 6*time.Second {
		t.Fatalf("small visual activity must survive: got %+v err=%v", got, err)
	}
}

func TestDetectSafeEdgeRangeKeepsOriginalFrameRatePhase(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	const audio = "aevalsrc='if(between(t,3,7),0.025*sin(2*PI*440*t),0)|0':s=48000:d=10:c=stereo"
	t.Run("60 CFR to 30", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cfr.mkv")
		audioCommand(t, ffmpeg, "-f", "lavfi", "-i",
			"color=blue:s=64x64:r=60:d=10,drawbox=x=2:y=2:w=4:h=4:c=red:t=fill:enable='between(t,3,6.99)'",
			"-f", "lavfi", "-i", audio, "-c:v", "ffv1", "-c:a", "pcm_f32le", path)
		got, err := DetectSafeEdgeRange(t.Context(), ffmpeg, path, audioProbe(t, ffprobe, path), 30)
		if err != nil || got.StartFrame != 118 || got.EndFrame != 482 || got.FrameStep != 2 ||
			got.Start != 1966666667*time.Nanosecond || got.End != 8033333333*time.Nanosecond {
			t.Fatalf("ranged cadence must lie on the original output grid: got %+v err=%v", got, err)
		}
	})
	t.Run("real VFR with nominal 30", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "vfr.mp4")
		audioCommand(t, ffmpeg, "-f", "lavfi", "-i", "color=blue:s=64x64:r=30:d=10", "-f", "lavfi", "-i", audio,
			"-vf", "settb=1/60000,setpts=(N+if(lt(N\\,299)*mod(N\\,2)\\,0.7\\,0))*2000", "-fps_mode", "passthrough",
			"-enc_time_base", "filter", "-c:v", "libx264", "-bf", "0", "-c:a", "aac", path)
		source := audioProbe(t, ffprobe, path)
		video, _ := source.Video()
		if !MatchesFrameRate(video, 30) {
			t.Fatalf("VFR fixture should advertise average 30fps: %+v", video)
		}
		got, err := DetectSafeEdgeRange(t.Context(), ffmpeg, path, source, 30)
		if err != nil || got.Trimmed() {
			t.Fatalf("average alone cannot prove CFR: got %+v err=%v", got, err)
		}
	})
	t.Run("nonzero container origin", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "offset.mp4")
		audioCommand(t, ffmpeg, "-f", "lavfi", "-i", "color=blue:s=64x64:r=30:d=10", "-f", "lavfi", "-i", audio,
			"-c:v", "libx264", "-c:a", "alac", "-output_ts_offset", "5", path)
		source := audioProbe(t, ffprobe, path)
		if source.Format.StartTime == "0.000000" {
			t.Fatalf("fixture should start at a nonzero timestamp: %+v", source)
		}
		got, err := DetectSafeEdgeRange(t.Context(), ffmpeg, path, source, 30)
		if err != nil || !got.Trimmed() || got.Start < 1500*time.Millisecond || got.Start > 2*time.Second || got.End < 8*time.Second || got.End > 8500*time.Millisecond {
			t.Fatalf("cut must use the source-relative clock: %+v, err=%v", got, err)
		}
	})
}
