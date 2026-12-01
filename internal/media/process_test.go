package media

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestInspectRejectsOutputHeldOpenByChild(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "holder.pid")
	t.Setenv("OBS_TEST_MEDIA_PIPE_PIDFILE", pidPath)
	t.Cleanup(func() { stopMediaFixtureHolder(pidPath) })
	probe := filepath.Join(dir, "ffprobe")
	script := `#!/bin/sh
/bin/sleep 6 &
printf '%s\n' "$!" > "$OBS_TEST_MEDIA_PIPE_PIDFILE"
printf '%s\n' '{"streams":[{"index":0,"codec_type":"video"}]}'
`
	if err := os.WriteFile(probe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := Inspect(context.Background(), probe, "synthetic.mp4")
	if !errors.Is(err, exec.ErrWaitDelay) || len(got.Streams) != 0 {
		t.Fatalf("incomplete probe was accepted: streams=%+v err=%v", got.Streams, err)
	}
}

func TestCanceledDecoderClosesReadWhileEscapedChildHoldsStdout(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "holder.pid")
	t.Setenv("OBS_TEST_MEDIA_PIPE_PIDFILE", pidPath)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_TEST_MEDIA_PIPE_HELPER", executable)
	wrapper := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nexec \"$OBS_TEST_MEDIA_PIPE_HELPER\" -test.run '^TestEscapedMediaPipeFixture$'\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	decoder, err := startAudioDecoder(ctx, wrapper, "synthetic.wav", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.close()
	result := make(chan error, 1)
	go func() {
		_, readErr := decoder.readBlock()
		result <- readErr
	}()
	defer func() {
		cancel()
		stopMediaFixtureHolder(pidPath)
		if result != nil {
			<-result
		}
	}()
	for deadline := time.Now().Add(4 * time.Second); ; {
		if bytes, _ := os.ReadFile(pidPath); strings.TrimSpace(string(bytes)) != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pipe fixture did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err = <-result:
		result = nil
	case <-time.After(time.Second):
		t.Fatal("canceled decoder kept reading the inherited stdout")
	}
	if err == nil {
		t.Fatal("canceled decoder returned successful samples")
	}
}

func TestVerifyAudioRejectsInheritedStdoutAfterCleanExit(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "holder.pid")
	t.Setenv("OBS_TEST_MEDIA_PIPE_PIDFILE", pidPath)
	t.Cleanup(func() { stopMediaFixtureHolder(pidPath) })
	pcmFile := filepath.Join(dir, "tone.pcm")
	pcmBytes := make([]byte, audioRate*8)
	for i := 0; i < audioRate; i++ {
		sample := math.Float32bits(float32(0.2 * math.Sin(2*math.Pi*443*float64(i)/audioRate)))
		binary.LittleEndian.PutUint32(pcmBytes[i*8:], sample)
		binary.LittleEndian.PutUint32(pcmBytes[i*8+4:], sample)
	}
	if err := os.WriteFile(pcmFile, pcmBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_TEST_MEDIA_PCM", pcmFile)
	wrapper := filepath.Join(dir, "ffmpeg")
	script := `#!/bin/sh
/bin/cat "$OBS_TEST_MEDIA_PCM" || exit 1
/bin/sleep 6 2>/dev/null &
printf '%s\n' "$!" >> "$OBS_TEST_MEDIA_PIPE_PIDFILE"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	probe := Probe{Streams: []Stream{{CodecType: "audio", Channels: 2, Duration: "1"}}, Format: Format{Duration: "1"}}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	proof, err := VerifyAudio(ctx, wrapper, pcmFile, pcmFile, probe, probe, false)
	fullPCM := len(proof.SourceSamples) == 1 && proof.SourceSamples[0] == audioRate &&
		len(proof.OutputSamples) == 1 && proof.OutputSamples[0] == audioRate
	if !errors.Is(err, exec.ErrWaitDelay) || proof.Complete || !fullPCM {
		t.Fatalf("PCM with an unclosed decoder output was accepted: proof=%+v err=%v", proof, err)
	}
}

func TestDecoderCanDrainBufferedPCMAfterIdle(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nprintf '\\000\\000\\000\\000\\000\\000\\000\\000'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	decoder, err := startAudioDecoder(ctx, wrapper, "synthetic.wav", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.close()
	select {
	case <-decoder.waitDone:
	case <-ctx.Done():
		t.Fatal("fixture did not exit with buffered PCM")
	}
	time.Sleep(decoder.cmd.WaitDelay + 200*time.Millisecond)
	got, err := decoder.readBlock()
	if err != nil || len(got) != 2 || got[0] != 0 || got[1] != 0 || !decoder.done {
		t.Fatalf("buffered stereo frame was lost while the consumer was idle: %v, %v", got, err)
	}
}

func TestCanceledDecoderCleansGroupAfterEOF(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "holder.pid")
	release := filepath.Join(dir, "release")
	heartbeat := filepath.Join(dir, "heartbeat")
	t.Setenv("OBS_TEST_MEDIA_PIPE_PIDFILE", pidPath)
	t.Setenv("OBS_TEST_MEDIA_RELEASE", release)
	t.Setenv("OBS_TEST_MEDIA_HEARTBEAT", heartbeat)
	t.Cleanup(func() { stopMediaFixtureHolder(pidPath) })
	wrapper := filepath.Join(dir, "ffmpeg")
	script := `#!/bin/sh
(
    i=0
    while [ ! -e "$OBS_TEST_MEDIA_RELEASE" ] && [ "$i" -lt 200 ]; do
        /bin/sleep 0.02
        i=$((i + 1))
    done
    if [ -e "$OBS_TEST_MEDIA_RELEASE" ]; then
        printf 'still running\n' > "$OBS_TEST_MEDIA_HEARTBEAT"
    fi
) </dev/null >/dev/null 2>/dev/null &
printf '%s\n' "$!" > "$OBS_TEST_MEDIA_PIPE_PIDFILE"
printf '\000\000\000\000\000\000\000\000'
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	decoder, err := startAudioDecoder(ctx, wrapper, "synthetic.wav", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.close()
	if samples, err := decoder.readBlock(); err != nil || len(samples) != 2 || !decoder.done {
		t.Fatalf("fixture did not finish its PCM stream: %v, %v", samples, err)
	}
	pidBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatal(err)
	}
	group, err := syscall.Getpgid(pid)
	if err != nil || group != decoder.cmd.SysProcAttr.Pgid {
		t.Fatalf("fixture child is not in the decoder group: group=%d err=%v", group, err)
	}
	cancel()
	decoder.close()
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(400 * time.Millisecond); time.Now().Before(deadline); {
		if _, err := os.Stat(heartbeat); err == nil {
			t.Fatal("descendant kept running after decoder cleanup")
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func stopMediaFixtureHolder(pidPath string) {
	bytes, err := os.ReadFile(pidPath)
	if err != nil {
		return
	}
	for _, field := range strings.Fields(string(bytes)) {
		pid, err := strconv.Atoi(field)
		if err == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func TestEscapedMediaPipeFixture(t *testing.T) {
	pidPath := os.Getenv("OBS_TEST_MEDIA_PIPE_PIDFILE")
	if pidPath == "" {
		t.Skip("decoder fixture child only")
	}
	holder := exec.Command("/bin/sleep", "6")
	holder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	holder.Stdout = os.Stdout
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(holder.Process.Pid)), 0o600); err != nil {
		_ = holder.Process.Kill()
		_ = holder.Wait()
		t.Fatal(err)
	}
	_ = holder.Wait()
}
