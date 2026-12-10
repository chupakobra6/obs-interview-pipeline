package media

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyVideoPlaybackSeparatesVideoFromContainerDuration(t *testing.T) {
	ffmpeg, ffprobe := audioTools(t)
	dir := t.TempDir()
	makeVideo := func(name, start, duration string) (string, Probe) {
		t.Helper()
		path := filepath.Join(dir, name)
		audioCommand(t, ffmpeg, "-itsoffset", start, "-f", "lavfi", "-i", "testsrc2=s=160x120:r=10:d="+duration,
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4", "-c:v", "mpeg4", "-c:a", "aac", path)
		probe, err := Inspect(t.Context(), ffprobe, path)
		if err != nil {
			t.Fatal(err)
		}
		return path, probe
	}
	sourcePath, source := makeVideo("source.mkv", "0.6", "3")
	sourceVideo, _ := source.Video()
	if sourceVideo.Duration != "" && sourceVideo.Duration != "N/A" {
		t.Fatalf("fixture must exercise the missing stream duration fallback: %q", sourceVideo.Duration)
	}
	for _, scenario := range []struct{ name, start, duration, wantError string }{
		{name: "full", start: "0.6", duration: "3"},
		{name: "short", start: "0.6", duration: "1", wantError: "video stream duration differs"},
		{name: "shifted", start: "0", duration: "3", wantError: "video start relative to the recording differs"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			path, probe := makeVideo(scenario.name+".mp4", scenario.start, scenario.duration)
			if duration := probe.DurationSeconds(); duration < 3.9 || duration > 4.1 {
				t.Fatalf("fixture needs audio covering the full container duration, got %.3fs", duration)
			}
			err := VerifyVideoPlayback(t.Context(), ffmpeg, sourcePath, path, source, probe)
			if scenario.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), scenario.wantError) {
				t.Fatalf("expected %q, got %v", scenario.wantError, err)
			}
		})
	}
}
