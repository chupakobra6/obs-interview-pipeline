package media

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVerifyAudioRangeUsesOriginalTrackTimelines(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mov")
	// One track starts later and ends earlier. Use an origin other than zero so
	// a sample range accidentally applied per stream fails.
	audioCommand(t, ffmpeg, "-copyts",
		"-itsoffset", "2", "-f", "lavfi", "-i", "aevalsrc='0.20*sin(2*PI*(223+50*t)*t)*between(t,1.25,5.9)':s=48000:d=8",
		"-itsoffset", "3.25", "-f", "lavfi", "-i", "aevalsrc='0.18*sin(2*PI*(1700+20*t)*t)*between(t,0.3,4.4)':s=48000:d=6",
		"-map", "0:a", "-map", "1:a", "-c:a", "pcm_f32le", source)
	ctx := context.Background()
	digest, err := FileSHA256(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	sourceProbe := audioProbe(t, ffprobe, source)
	edge := EdgeRange{
		Start: 500 * time.Millisecond, End: 6500 * time.Millisecond, SourceDuration: 8 * time.Second,
		VideoEnd: 8 * time.Second, StartFrame: 12, EndFrame: 156, FrameStep: 1, SourceSHA256: digest,
	}
	for _, mode := range []struct {
		name  string
		merge bool
	}{
		{name: "preserve"},
		{name: "merge", merge: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			const aligned = "aresample=48000:async=1:first_pts=0,"
			const retained = aligned + "atrim=start=0.5:end=6.5,asetpts=PTS-STARTPTS"
			for _, variant := range []struct {
				name        string
				secondTrack string
				headOnly    bool
				wantFailure bool
			}{
				{name: "kept", secondTrack: retained},
				{name: "head only keeps each original end", secondTrack: aligned + "atrim=start=0.5,asetpts=PTS-STARTPTS", headOnly: true},
				{name: "shifted content", secondTrack: aligned + "atrim=start=1:end=7,asetpts=PTS-STARTPTS", wantFailure: true},
				{name: "lost tail padded with silence", secondTrack: aligned + "atrim=start=0.5:end=4.5,asetpts=PTS-STARTPTS,apad=whole_dur=6", wantFailure: true},
			} {
				t.Run(variant.name, func(t *testing.T) {
					output := filepath.Join(t.TempDir(), "output.m4a")
					plan, firstTrack := edge, retained
					wantSource := []int64{6 * audioRate, 6 * audioRate}
					if variant.headOnly {
						plan.End = plan.SourceDuration
						plan.EndFrame = 192
						firstTrack = aligned + "atrim=start=0.5,asetpts=PTS-STARTPTS"
						wantSource = []int64{360000, 324000}
					}
					filters := "[0:a:0]" + firstTrack + "[first];[0:a:1]" + variant.secondTrack + "[second]"
					maps := []string{"-map", "[first]", "-map", "[second]"}
					if mode.merge {
						filters += ";[first][second]amix=inputs=2:normalize=0:duration=longest,volume=0.5[mix]"
						maps = []string{"-map", "[mix]"}
					}
					args := append([]string{"-copyts", "-start_at_zero", "-i", source, "-filter_complex", filters}, maps...)
					audioCommand(t, ffmpeg, append(args, "-c:a", "aac", "-b:a", "160k", output)...)
					outputProbe := audioProbe(t, ffprobe, output)
					if math.Abs(outputProbe.DurationSeconds()-plan.Duration().Seconds()) > 0.05 {
						t.Fatalf("fixture has wrong duration: %.3fs", outputProbe.DurationSeconds())
					}
					proof, err := VerifyAudioRange(ctx, ffmpeg, source, output, sourceProbe, outputProbe, mode.merge, plan)
					if variant.wantFailure {
						var quality *AudioQualityError
						if err == nil || proof.Complete || (!errors.As(err, &quality) && !strings.Contains(err.Error(), "unexpected audio during source silence")) {
							t.Fatalf("expected PCM content failure despite correct duration, got %+v: %v", proof, err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if err = proof.ValidateRange(plan); err != nil {
						t.Fatal(err)
					}
					if err = proof.ValidateSource(ctx, source); err != nil {
						t.Fatal(err)
					}
					if err = proof.ValidateOutput(ctx, output); err != nil {
						t.Fatal(err)
					}
					wantOriginal := []int64{384000, 348000}
					for i, n := range proof.SourceSamples {
						if n != wantSource[i] || proof.OriginalSourceSamples[i] != wantOriginal[i] {
							t.Fatalf("lost original or retained sample coverage: %+v", proof)
						}
					}
					if err = proof.ValidateRange(EdgeRange{}); err == nil {
						t.Fatal("trimmed proof accepted for untrimmed output")
					}
					other := plan
					other.Start += time.Millisecond
					if err = proof.ValidateRange(other); err == nil {
						t.Fatal("trimmed proof accepted for different range")
					}
				})
			}
		})
	}
}

func TestVerifyAudioRangeChecksOriginalEOFAfterEndCut(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mov")
	output := filepath.Join(dir, "output.m4a")
	audioCommand(t, ffmpeg,
		"-f", "lavfi", "-i", "aevalsrc='0.2*sin(2*PI*443*t)*lt(t,5)':s=48000:d=8", "-c:a", "pcm_f32le", source)
	audioCommand(t, ffmpeg, "-i", source, "-af", "atrim=end=6", "-c:a", "aac", output)
	ctx := context.Background()
	digest, err := FileSHA256(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	edge := EdgeRange{
		End: 6 * time.Second, SourceDuration: 8 * time.Second,
		VideoEnd: 8 * time.Second, EndFrame: 144, FrameStep: 1, SourceSHA256: digest,
	}
	sourceProbe, outputProbe := audioProbe(t, ffprobe, source), audioProbe(t, ffprobe, output)
	if _, err = VerifyAudioRange(ctx, ffmpeg, source, output, sourceProbe, outputProbe, false, edge); err != nil {
		t.Fatalf("valid control: %v", err)
	}
	// The decoder stops after the retained interval, so a verifier that reads
	// only the samples that reach the output cannot notice this early EOF.
	wrapper := filepath.Join(dir, "ffmpeg-wrapper")
	t.Setenv("AUDIO_TEST_FFMPEG", ffmpeg)
	script := `#!/bin/sh
if [ -z "$AUDIO_TEST_RANGE_SOURCE" ]; then
 exec "$AUDIO_TEST_FFMPEG" -t "$AUDIO_TEST_DECODE_SECONDS" "$@"
fi
for arg do
 if [ "$arg" = "$AUDIO_TEST_RANGE_SOURCE" ]; then
  exec "$AUDIO_TEST_FFMPEG" -t "$AUDIO_TEST_DECODE_SECONDS" "$@"
 fi
done
exec "$AUDIO_TEST_FFMPEG" "$@"
`
	if err = os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Run("source EOF after cut misses declared end", func(t *testing.T) {
		t.Setenv("AUDIO_TEST_RANGE_SOURCE", source)
		t.Setenv("AUDIO_TEST_DECODE_SECONDS", "7")
		proof, err := VerifyAudioRange(ctx, wrapper, source, output, sourceProbe, outputProbe, false, edge)
		if err == nil || !strings.Contains(err.Error(), "differs from declared end") || proof.Complete {
			t.Fatalf("valid retained interval hides early source EOF: %+v, %v", proof, err)
		}
	})
	t.Run("matching EOF before retained end without stream metadata", func(t *testing.T) {
		t.Setenv("AUDIO_TEST_RANGE_SOURCE", "")
		t.Setenv("AUDIO_TEST_DECODE_SECONDS", "4")
		sourceProbe.Streams[0].Duration = ""
		outputProbe.Streams[0].Duration = ""
		proof, err := VerifyAudioRange(ctx, wrapper, source, output, sourceProbe, outputProbe, false, edge)
		if err == nil || !strings.Contains(err.Error(), "is before retained range end") || proof.Complete {
			t.Fatalf("matching prefixes hide an incomplete retained range: %+v, %v", proof, err)
		}
	})
}

func TestVerifyAudioRangeRejectsCuttingNonSilentAudio(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	ctx := context.Background()
	source := audioSource(t, ffmpeg, "aevalsrc='0.1*sin(2*PI*443*t)*between(t,1,7)':s=48000:d=8")
	digest, err := FileSHA256(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	sourceProbe := audioProbe(t, ffprobe, source)
	for _, test := range []struct {
		name        string
		filter      string
		start, end  int64
		wantContext string
	}{
		{name: "head", filter: "atrim=start=2", start: 2, end: 8, wantContext: "before retained range"},
		{name: "tail", filter: "atrim=end=6", start: 0, end: 6, wantContext: "after retained range"},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output.m4a")
			audioCommand(t, ffmpeg, "-i", source, "-af", test.filter+",asetpts=PTS-STARTPTS", "-c:a", "aac", output)
			edge := EdgeRange{
				Start: time.Duration(test.start) * time.Second, End: time.Duration(test.end) * time.Second,
				SourceDuration: 8 * time.Second, VideoEnd: 8 * time.Second, StartFrame: test.start * 24,
				EndFrame: test.end * 24, FrameStep: 1, SourceSHA256: digest,
			}
			proof, err := VerifyAudioRange(ctx, ffmpeg, source, output, sourceProbe, audioProbe(t, ffprobe, output), false, edge)
			if err == nil || !strings.Contains(err.Error(), test.wantContext+": discarded audio is not silent") || proof.Complete {
				t.Fatalf("matching output must not justify cutting active edge: %+v, %v", proof, err)
			}
		})
	}
}
