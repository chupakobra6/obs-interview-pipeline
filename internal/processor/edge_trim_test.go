package processor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
	"github.com/chupakobra6/obs-interview-pipeline/internal/media"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
)

func TestRejectedTrimRetriesOnlyUnchangedSource(t *testing.T) {
	for _, name := range []string{"full recording", "changed source"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testConfig(t.TempDir())
			source := filepath.Join(cfg.AllowedInputDir, "fixture.mp4")
			if err := os.MkdirAll(cfg.AllowedInputDir, 0o700); err != nil {
				t.Fatal(err)
			}
			data := make([]byte, 1000)
			if err := os.WriteFile(source, data, 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(source)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := media.FileSHA256(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			p := successfulPipeline(cfg, source, os.Remove)
			p.DetectEdgeRange = func(context.Context, string, string, media.Probe, int) (media.EdgeRange, error) {
				return media.EdgeRange{
					Start: 2 * time.Second, End: 8 * time.Second, SourceDuration: 10 * time.Second, VideoEnd: 10 * time.Second,
					StartFrame: 60, EndFrame: 240, FrameStep: 1, SourceSHA256: digest,
				}, nil
			}
			ordinary := p.Compressor
			encodes := 0
			p.Compressor = compressorFunc(func(ctx context.Context, input, output string, sourceProbe media.Probe, options policy.Options, settings EncodeSettings) (Compression, error) {
				encodes++
				if settings.EdgeTrim == nil {
					return ordinary.Compress(ctx, input, output, sourceProbe, options, settings)
				}
				if name == "changed source" {
					data[0] = 1
					if err := os.WriteFile(source, data, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(source, info.ModTime(), info.ModTime()); err != nil {
						t.Fatal(err)
					}
				}
				return Compression{}, errors.New("fixture trim failed")
			})
			result, err := p.Process(ctx, source, policy.Options{AudioMode: policy.AudioPreserve, DeleteSource: true})
			if name == "changed source" {
				if err == nil || !strings.Contains(err.Error(), "source changed") || encodes != 1 {
					t.Fatalf("changed source reached full fallback (%d encodes): %v", encodes, err)
				}
				if _, err := os.Stat(source); err != nil {
					t.Fatalf("changed source not kept: %v", err)
				}
				return
			}
			if err != nil || encodes != 2 || result.Compression.EdgeTrim != nil || !strings.Contains(result.Compression.EdgeTrimFallback, "fixture trim failed") {
				t.Fatalf("valid full recording did not replace rejected trim: %+v, %d encodes, %v", result.Compression, encodes, err)
			}
		})
	}
}

func TestTrimUpgradeKeepsVerifiedFullCheckpointAndManifest(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t.TempDir())
	source := filepath.Join(cfg.AllowedInputDir, "before-edge-trim.mp4")
	if err := os.MkdirAll(cfg.AllowedInputDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	p := successfulPipeline(cfg, source, os.Remove)
	probe := p.Probe
	p.Probe = func(ctx context.Context, command, path string) (media.Probe, error) {
		result, err := probe(ctx, command, path)
		result.Format.StartTime = "0.000000"
		result.Chapters = []media.Chapter{{ID: 1}}
		return result, err
	}
	transcriber := p.Transcriber
	p.Transcriber = transcriberFunc(func(context.Context, string, string) (asr.Result, error) {
		return asr.Result{}, errors.New("fixture ASR needs retry")
	})
	options := policy.Options{AudioMode: policy.AudioPreserve}
	if _, err := p.Process(ctx, source, options); err == nil || !strings.Contains(err.Error(), "fixture ASR needs retry") {
		t.Fatalf("expected compression checkpoint: %v", err)
	}
	resolved, err := p.resolveInputPath(source)
	if err != nil {
		t.Fatal(err)
	}
	checkpointPath := filepath.Join(p.processingDir(resolved), "compression-checkpoint.json")
	payload, err := os.ReadFile(checkpointPath)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint compressionCheckpoint
	if err := json.Unmarshal(payload, &checkpoint); err != nil {
		t.Fatal(err)
	}
	checkpoint.Version = legacyCheckpointVersion
	for _, probe := range []*media.Probe{&checkpoint.SourceProbe, &checkpoint.OutputProbe} {
		probe.Format.StartTime, probe.Chapters = "", nil
	}
	if err := writeJSON(checkpointPath, checkpoint); err != nil {
		t.Fatal(err)
	}
	p.Compressor = compressorFunc(func(context.Context, string, string, media.Probe, policy.Options, EncodeSettings) (Compression, error) {
		t.Fatal("proof from pre-trim checkpoint was not reused")
		return Compression{}, nil
	})
	p.Transcriber = transcriber
	result, err := p.Process(ctx, source, options)
	if err != nil {
		t.Fatal(err)
	}
	payload, err = os.ReadFile(result.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved manifest
	if err := json.Unmarshal(payload, &saved); err != nil {
		t.Fatal(err)
	}
	saved.Version = legacyManifestVersion
	for _, probe := range []*media.Probe{&saved.SourceProbe, &saved.OutputProbe} {
		probe.Format.StartTime, probe.Chapters = "", nil
	}
	if err := writeJSON(result.ManifestPath, saved); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Process(ctx, source, options); err != nil {
		t.Fatalf("pre-trim manifest stopped replaying: %v", err)
	}
}
