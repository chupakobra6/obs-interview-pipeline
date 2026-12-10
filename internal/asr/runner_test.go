package asr

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
)

func TestTranscribeCancellationStopsHarvestBuildDescendants(t *testing.T) {
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBS_ASR_HELPER", executable)
	t.Setenv("OBS_ASR_HELPER_ROOT", root)
	makefile := "build:\n\t@\"$${OBS_ASR_HELPER}\" -test.run '^TestHarvestBuildHelperProcess$$'\n"
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(makefile), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := Runner{Config: config.Config{MakeCommand: makePath, TelegramHarvestRoot: root}}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := runner.Transcribe(ctx, filepath.Join(root, "synthetic.mp4"), filepath.Join(root, "work"))
		result <- err
	}()
	defer func() {
		cancel()
		if result != nil {
			<-result
		}
	}()
	marker := filepath.Join(root, "started")
	for deadline := time.Now().Add(3 * time.Second); ; {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("compiler fixture did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	started := time.Now()
	cancel()
	err = <-result
	result = nil
	t.Logf("cancel returned after %s (%v)", time.Since(started), err)
	if time.Since(started) > 700*time.Millisecond || !errors.Is(err, context.Canceled) {
		t.Fatalf("build exceeded cancellation budget or lost cancel cause: %v", err)
	}
	lock, err := os.Open(filepath.Join(root, "compiler.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("compiler descendant still holds its lock: %v", err)
	}
}

func TestHarvestBuildHelperProcess(t *testing.T) {
	root := os.Getenv("OBS_ASR_HELPER_ROOT")
	if root == "" {
		t.Skip("compiler fixture child only")
	}
	signal.Ignore(syscall.SIGTERM)
	lock, err := os.OpenFile(filepath.Join(root, "compiler.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "started"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
}

func TestDecodeHarvestResponseValidatesContractAndTranscript(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "transcript.txt")
	if err := os.WriteFile(transcriptPath, []byte("Проверка общей расшифровки."), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(harvestResponse{
		ContractVersion:   harvestContractVersion,
		Status:            "ok",
		ProfileID:         harvestProfileID,
		ValidationStatus:  harvestValidationCoverage,
		Text:              "Проверка общей расшифровки.",
		SpeechDetected:    true,
		Engine:            "whispercpp",
		Backend:           json.RawMessage(`{"owned_by":"telegram-harvest"}`),
		Diagnostics:       json.RawMessage(`{"opaque":true}`),
		LanguageDetection: 750000000,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := decodeHarvestResponse(payload, transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if result.ContractVersion != harvestContractVersion || result.ProfileID != harvestProfileID ||
		result.ValidationStatus != harvestValidationCoverage || result.Engine != "whispercpp" ||
		result.LanguageDetection != 750000000 || !json.Valid(result.Diagnostics) {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestToolEnvironmentProvidesHomebrewToLaunchAgentChild(t *testing.T) {
	runner := Runner{Config: config.Config{FFmpegCommand: "/opt/homebrew/bin/ffmpeg"}}
	var pathValue string
	for _, value := range runner.toolEnvironment() {
		if strings.HasPrefix(value, "PATH=") {
			pathValue = value
		}
	}
	if !strings.Contains(pathValue, "/opt/homebrew/bin") || !strings.Contains(pathValue, "/usr/bin") {
		t.Fatalf("unexpected tool PATH: %s", pathValue)
	}
}

func TestTranscribeArgsUseUnifiedAdaptiveProfile(t *testing.T) {
	args := transcribeArgs("/tmp/interview.mp4", "/tmp/transcript.txt", "ru")
	joined := strings.Join(args, " ")
	for _, want := range []string{"--profile main", "transcribe-file", "--language ru", "--input /tmp/interview.mp4", "--output /tmp/transcript.txt"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("transcribe args %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "--trusted-long-form") {
		t.Fatalf("transcribe args retain removed caller-owned ASR mode: %q", joined)
	}
}

func TestDecodeHarvestResponseRejectsWrongPublicContract(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "transcript.txt")
	if err := os.WriteFile(transcriptPath, []byte("file text"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := harvestResponse{
		ContractVersion:  harvestContractVersion,
		Status:           "ok",
		ProfileID:        harvestProfileID,
		ValidationStatus: harvestValidationCoverage,
		Text:             "file text",
	}
	tests := []struct {
		name   string
		mutate func(*harvestResponse)
		want   string
	}{
		{name: "version", mutate: func(value *harvestResponse) { value.ContractVersion-- }, want: "contract"},
		{name: "status", mutate: func(value *harvestResponse) { value.Status = "error" }, want: "status"},
		{name: "profile", mutate: func(value *harvestResponse) { value.ProfileID = "legacy-profile" }, want: "profile"},
		{name: "validation", mutate: func(value *harvestResponse) { value.ValidationStatus = "unknown" }, want: "validation status"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := base
			test.mutate(&value)
			payload, _ := json.Marshal(value)
			if _, err := decodeHarvestResponse(payload, transcriptPath); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestDecodeHarvestResponseAcceptsAdaptiveShortResult(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "transcript.txt")
	if err := os.WriteFile(transcriptPath, []byte("Короткая запись."), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(harvestResponse{
		ContractVersion: harvestContractVersion, Status: "ok", ProfileID: harvestProfileID,
		ValidationStatus: harvestValidationTranscribed, Text: "Короткая запись.", SpeechDetected: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := decodeHarvestResponse(payload, transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if result.ValidationStatus != harvestValidationTranscribed {
		t.Fatalf("validation status = %q", result.ValidationStatus)
	}
}

func TestDecodeHarvestResponseAcceptsNoSpeechWithEmptyTranscript(t *testing.T) {
	transcriptPath := filepath.Join(t.TempDir(), "transcript.txt")
	if err := os.WriteFile(transcriptPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"contract_version":4,"status":"ok","profile_id":"adaptive-media-v2","validation_status":"no-speech","speech_detected":false}`)
	result, err := decodeHarvestResponse(payload, transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if result.ValidationStatus != harvestValidationNoSpeech || result.SpeechDetected || result.Text != "" {
		t.Fatalf("unexpected no-speech result: %+v", result)
	}
}

func TestDecodeHarvestResponseRejectsConflictingNoSpeech(t *testing.T) {
	transcriptPath := filepath.Join(t.TempDir(), "transcript.txt")
	if err := os.WriteFile(transcriptPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, payload := range [][]byte{
		[]byte(`{"contract_version":4,"status":"ok","profile_id":"adaptive-media-v2","validation_status":"no-speech","speech_detected":true}`),
		[]byte(`{"contract_version":4,"status":"ok","profile_id":"adaptive-media-v2","validation_status":"no-speech","text":"speech"}`),
	} {
		if _, err := decodeHarvestResponse(payload, transcriptPath); err == nil || !strings.Contains(err.Error(), "no-speech result") {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}

func TestDecodeHarvestResponseRejectsTranscriptWithoutDetectedSpeech(t *testing.T) {
	transcriptPath := filepath.Join(t.TempDir(), "transcript.txt")
	if err := os.WriteFile(transcriptPath, []byte("Речь"), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"contract_version":4,"status":"ok","profile_id":"adaptive-media-v2","validation_status":"transcribed","speech_detected":false,"text":"Речь"}`)
	if _, err := decodeHarvestResponse(payload, transcriptPath); err == nil || !strings.Contains(err.Error(), "without detected speech") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDecodeHarvestResponseRejectsTranscriptMismatch(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "transcript.txt")
	if err := os.WriteFile(transcriptPath, []byte("file text"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := harvestResponse{
		ContractVersion:  harvestContractVersion,
		Status:           "ok",
		ProfileID:        harvestProfileID,
		ValidationStatus: harvestValidationCoverage,
	}
	base.Text = "JSON text"
	base.SpeechDetected = true
	payload, _ := json.Marshal(base)
	if _, err := decodeHarvestResponse(payload, transcriptPath); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("unexpected mismatch error: %v", err)
	}
}

func TestDecodeHarvestResponseRejectsEmptyInterviewTranscript(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "transcript.txt")
	if err := os.WriteFile(transcriptPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(harvestResponse{
		ContractVersion:  harvestContractVersion,
		Status:           "ok",
		ProfileID:        harvestProfileID,
		ValidationStatus: harvestValidationCoverage,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeHarvestResponse(payload, transcriptPath); err == nil || !strings.Contains(err.Error(), "no transcript") {
		t.Fatalf("unexpected empty transcript error: %v", err)
	}
}

func TestValidateRuntimeCheckResponseUsesPublicContract(t *testing.T) {
	payload := []byte(`{"contract_version":4,"status":"ok","profile_id":"adaptive-media-v2","validation_status":"runtime-ready","backend":{"language":"ru","arbitrary":true}}`)
	if err := ValidateRuntimeCheckResponse(payload, "ru"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRuntimeCheckResponse(payload, "en"); err == nil || !strings.Contains(err.Error(), "requested language") {
		t.Fatalf("check accepted the wrong configured language: %v", err)
	}
	for _, invalid := range [][]byte{
		[]byte(`{"contract_version":3,"status":"ok","profile_id":"adaptive-media-v2","validation_status":"runtime-ready"}`),
		[]byte(`{"contract_version":4,"status":"ok","profile_id":"adaptive-media-v1","validation_status":"runtime-ready"}`),
		[]byte(`{"contract_version":4,"status":"ok","profile_id":"legacy-profile","validation_status":"runtime-ready"}`),
		[]byte(`{"contract_version":4,"status":"ok","profile_id":"adaptive-media-v2","validation_status":"coverage-validated"}`),
	} {
		if err := ValidateRuntimeCheckResponse(invalid, "ru"); err == nil {
			t.Fatalf("invalid check response was accepted: %s", invalid)
		}
	}
}
