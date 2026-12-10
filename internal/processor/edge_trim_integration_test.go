package processor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
	"github.com/chupakobra6/obs-interview-pipeline/internal/media"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
)

func TestDisposableEdgeTrim(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	cfg := testConfig(t.TempDir())
	if output, err := exec.Command(cfg.FFmpegCommand, "-hide_banner", "-encoders").CombinedOutput(); err != nil || !strings.Contains(string(output), "hevc_videotoolbox") {
		t.Skip("hevc_videotoolbox unavailable")
	}
	cfg.OutputWidth, cfg.OutputHeight = 160, 128
	if err := os.MkdirAll(cfg.AllowedInputDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		mode string
		fps  int
	}{
		{policy.AudioPreserve, 30},
		{policy.AudioMerge, 60},
	} {
		t.Run(test.mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			source := filepath.Join(cfg.AllowedInputDir, "edge-"+test.mode+".mkv")
			// A tiny frame change just past the four-second mark makes the
			// unaligned 60fps cut odd. A second overlay only on the exact
			// five-second frame must survive the existing 30fps conversion.
			video := fmt.Sprintf("color=blue:s=160x128:r=%d:d=10,drawbox=x=2:y=2:w=4:h=4:c=white:t=fill:enable='eq(n,%d)',drawbox=x=40:y=40:w=80:h=60:c=yellow:t=fill:enable='eq(n,%d)'", test.fps, 4*test.fps+1, 5*test.fps)
			audio := "aevalsrc='if(between(t,5,6),0.12*sin(2*PI*%d*t),0)':s=48000:d=10"
			args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", video,
				"-f", "lavfi", "-i", fmt.Sprintf(audio, 440), "-f", "lavfi", "-i", fmt.Sprintf(audio, 660),
				"-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:v", "ffv1", "-c:a", "pcm_s16le", source}
			if output, err := exec.CommandContext(ctx, cfg.FFmpegCommand, args...).CombinedOutput(); err != nil {
				t.Fatalf("make source: %v: %s", err, output)
			}
			p := New(cfg)
			compressor := p.Compressor
			encodes := 0
			p.Compressor = compressorFunc(func(ctx context.Context, input, output string, source media.Probe, options policy.Options, settings EncodeSettings) (Compression, error) {
				encodes++
				return compressor.Compress(ctx, input, output, source, options, settings)
			})
			calls := 0
			p.Transcriber = transcriberFunc(func(ctx context.Context, input, work string) (asr.Result, error) {
				calls++
				expected := filepath.Join(filepath.Dir(work), "recording.mp4")
				if test.mode == policy.AudioPreserve {
					expected = filepath.Join(work, "asr.flac")
				}
				if input != expected {
					t.Fatalf("ASR did not receive the finished timeline: %s, want %s", input, expected)
				}
				probe, err := p.Probe(ctx, cfg.FFprobeCommand, input)
				if err != nil || math.Abs(probe.DurationSeconds()-4) > 0.1 {
					t.Fatalf("ASR input should cover the roughly four retained seconds, got %+v: %v", probe, err)
				}
				if calls == 1 {
					return asr.Result{}, errors.New("fixture ASR needs retry")
				}
				return syntheticTranscript("Расшифровка готового видео."), nil
			})
			options := policy.Options{AudioMode: test.mode, DeleteSource: true}
			if _, err := p.Process(ctx, source, options); err == nil || !strings.Contains(err.Error(), "fixture ASR needs retry") {
				t.Fatalf("first pass = %v", err)
			}
			firstEncodes := encodes
			result, err := p.Process(ctx, source, options)
			if err != nil || encodes != firstEncodes || calls != 2 {
				t.Fatalf("checkpoint retry: encodes=%d (was %d) ASR calls=%d, error=%v", encodes, firstEncodes, calls, err)
			}
			edge := result.Compression.EdgeTrim
			if edge == nil || edge.FrameStep != int64(test.fps/cfg.OutputFPS) || edge.Start <= 2*time.Second || edge.End >= 8*time.Second {
				t.Fatalf("unexpected retained range: %+v", result.Compression)
			}
			if err := result.AudioVerification.ValidateRange(*edge); err != nil {
				t.Fatal(err)
			}
			yellow := 5*cfg.OutputFPS - int(math.Round(edge.Start.Seconds()*float64(cfg.OutputFPS)))
			filter := fmt.Sprintf("select='eq(n,%d)',crop=32:32:56:46", yellow)
			pixels, err := exec.CommandContext(ctx, cfg.FFmpegCommand, "-nostdin", "-v", "error", "-i", result.VideoPath, "-vf", filter,
				"-frames:v", "1", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1").Output()
			if err != nil || len(pixels) != 32*32 || pixels[16*32+16] < 180 {
				t.Fatalf("single-frame overlay was dropped at the cut timeline (%d): %d bytes, %v", yellow, len(pixels), err)
			}
			if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("fixture source not deleted after full proof: %v", err)
			}
			if _, err := p.Process(ctx, source, options); err != nil || encodes != firstEncodes || calls != 2 {
				t.Fatalf("published retry repeated work or failed: %v", err)
			}
		})
	}
}
