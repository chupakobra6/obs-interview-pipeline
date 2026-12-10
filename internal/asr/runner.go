package asr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/process"
)

const (
	harvestContractVersion        = 4
	harvestProfileID              = "adaptive-media-v2"
	harvestValidationRuntimeReady = "runtime-ready"
	harvestValidationTranscribed  = "transcribed"
	harvestValidationNoSpeech     = "no-speech"
	harvestValidationCoverage     = "coverage-validated"
	harvestValidationFullCoverage = "full-speech-coverage-validated"
	HarvestValidationUnconfirmed  = "speech-coverage-unconfirmed"
)

type Result struct {
	ContractVersion   int             `json:"contract_version"`
	ProfileID         string          `json:"profile_id"`
	ValidationStatus  string          `json:"validation_status"`
	Text              string          `json:"text"`
	SpeechDetected    bool            `json:"speech_detected"`
	Engine            string          `json:"engine"`
	Backend           json.RawMessage `json:"backend"`
	FFmpeg            time.Duration   `json:"ffmpeg"`
	ModelColdStart    time.Duration   `json:"model_cold_start"`
	SpeechGate        time.Duration   `json:"speech_gate"`
	LongFormPrep      time.Duration   `json:"long_form_preparation"`
	LanguageDetection time.Duration   `json:"language_detection"`
	LeadingOffset     float64         `json:"leading_speech_offset_seconds,omitempty"`
	Diagnostics       json.RawMessage `json:"diagnostics,omitempty"`
	Inference         time.Duration   `json:"inference"`
	Total             time.Duration   `json:"total"`
	MetalConfirmed    bool            `json:"metal_confirmed"`
}

type Transcriber interface {
	Transcribe(context.Context, string, string) (Result, error)
}

type CoverageReportTranscriber interface {
	TranscribeCoverageReport(context.Context, string, string) (Result, error)
}

func (r Result) CoverageReportDuration() (float64, error) {
	if r.ContractVersion != harvestContractVersion || r.ProfileID != harvestProfileID ||
		(r.ValidationStatus != harvestValidationFullCoverage && r.ValidationStatus != HarvestValidationUnconfirmed) || !r.SpeechDetected || strings.TrimSpace(r.Text) == "" {
		return 0, fmt.Errorf("ASR did not provide a valid speech coverage report")
	}
	var diagnostics struct {
		Duration    float64 `json:"source_audio_duration_seconds"`
		Unconfirmed bool    `json:"speech_coverage_unconfirmed"`
	}
	if err := json.Unmarshal(r.Diagnostics, &diagnostics); err != nil {
		return 0, fmt.Errorf("decode speech coverage report diagnostics: %w", err)
	}
	if diagnostics.Duration <= 0 || math.IsNaN(diagnostics.Duration) || math.IsInf(diagnostics.Duration, 0) {
		return 0, fmt.Errorf("speech coverage report has no valid decoded duration")
	}
	if r.ValidationStatus == HarvestValidationUnconfirmed && !diagnostics.Unconfirmed {
		return 0, fmt.Errorf("unconfirmed speech coverage lacks diagnostics evidence")
	}
	if r.ValidationStatus == harvestValidationFullCoverage && diagnostics.Unconfirmed {
		return 0, fmt.Errorf("confirmed speech coverage conflicts with diagnostics")
	}
	return diagnostics.Duration, nil
}

type Runner struct {
	Config config.Config
}

type harvestResponse struct {
	ContractVersion   int             `json:"contract_version"`
	Status            string          `json:"status"`
	ProfileID         string          `json:"profile_id"`
	ValidationStatus  string          `json:"validation_status"`
	Text              string          `json:"text"`
	SpeechDetected    bool            `json:"speech_detected"`
	MetalConfirmed    bool            `json:"metal_confirmed"`
	Engine            string          `json:"engine"`
	Backend           json.RawMessage `json:"backend"`
	FFmpeg            time.Duration   `json:"ffmpeg"`
	ModelColdStart    time.Duration   `json:"model_cold_start"`
	SpeechGate        time.Duration   `json:"speech_gate"`
	LongFormPrep      time.Duration   `json:"long_form_preparation"`
	LanguageDetection time.Duration   `json:"language_detection"`
	LeadingOffset     float64         `json:"leading_speech_offset_seconds,omitempty"`
	Diagnostics       json.RawMessage `json:"diagnostics"`
	Inference         time.Duration   `json:"inference"`
	Total             time.Duration   `json:"total"`
}

func (r Runner) Transcribe(ctx context.Context, inputPath, workDir string) (Result, error) {
	return r.transcribe(ctx, inputPath, workDir, false)
}

func (r Runner) TranscribeCoverageReport(ctx context.Context, inputPath, workDir string) (Result, error) {
	return r.transcribe(ctx, inputPath, workDir, true)
}

func (r Runner) transcribe(ctx context.Context, inputPath, workDir string, coverageReport bool) (Result, error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return Result{}, fmt.Errorf("create ASR work dir: %w", err)
	}
	buildOutput, err := BuildHarvest(ctx, r.Config, r.toolEnvironment())
	if err != nil {
		return Result{}, fmt.Errorf("build telegram-harvest ASR entrypoint: %w: %s", err, compact(buildOutput))
	}
	transcriptPath := filepath.Join(workDir, "telegram-harvest-transcript.txt")
	args := transcribeArgs(inputPath, transcriptPath, r.Config.TranscriptionLanguage)
	if coverageReport {
		args = append(args, "--report-full-speech-coverage")
	}
	command := exec.CommandContext(ctx, r.Config.TelegramHarvestCommand, args...)
	command.Dir = r.Config.TelegramHarvestRoot
	command.Env = r.toolEnvironment()
	command.Cancel = func() error {
		return command.Process.Signal(syscall.SIGTERM)
	}
	command.WaitDelay = 10 * time.Second
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return Result{}, fmt.Errorf("telegram-harvest ASR: %w: %s", err, compact(stderr.Bytes()))
	}
	if coverageReport {
		return decodeHarvestResponseWithValidation(stdout.Bytes(), transcriptPath, []string{harvestValidationFullCoverage, HarvestValidationUnconfirmed})
	}
	return decodeHarvestResponse(stdout.Bytes(), transcriptPath)
}

func transcribeArgs(inputPath, transcriptPath, language string) []string {
	return []string{
		"--profile", "main",
		"transcribe-file",
		"--language", language,
		"--input", inputPath,
		"--output", transcriptPath,
	}
}

// BuildHarvest builds the local ASR entry point in a cancellable process group.
// A nil environment inherits the caller's environment.
func BuildHarvest(ctx context.Context, cfg config.Config, environment []string) ([]byte, error) {
	command := exec.CommandContext(ctx, cfg.MakeCommand, "-s", "-C", cfg.TelegramHarvestRoot, "build")
	command.Env = environment
	output, err := process.CombinedOutput(command)
	if err != nil {
		if cause := ctx.Err(); cause != nil {
			err = cause
		}
	}
	return output, err
}

func (r Runner) toolEnvironment() []string {
	pathValue := strings.Join([]string{
		filepath.Dir(r.Config.FFmpegCommand),
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}, string(os.PathListSeparator))
	environment := make([]string, 0, len(os.Environ())+1)
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "PATH=") {
			environment = append(environment, value)
		}
	}
	return append(environment, "PATH="+pathValue)
}

func decodeHarvestResponse(payload []byte, transcriptPath string) (Result, error) {
	return decodeHarvestResponseWithValidation(payload, transcriptPath,
		[]string{harvestValidationTranscribed, harvestValidationNoSpeech, harvestValidationCoverage})
}

func decodeHarvestResponseWithValidation(payload []byte, transcriptPath string, validation []string) (Result, error) {
	var response harvestResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return Result{}, fmt.Errorf("decode telegram-harvest ASR response: %w: %s", err, compact(payload))
	}
	if err := validateHarvestContract(
		response.ContractVersion,
		response.Status,
		response.ProfileID,
		response.ValidationStatus,
		validation,
		"",
	); err != nil {
		return Result{}, err
	}
	if err := validateTranscriptSpeech(response.ValidationStatus, response.SpeechDetected, response.Text); err != nil {
		return Result{}, err
	}
	transcript, err := os.ReadFile(transcriptPath)
	if err != nil {
		return Result{}, fmt.Errorf("read telegram-harvest transcript: %w", err)
	}
	if strings.TrimSpace(string(transcript)) != strings.TrimSpace(response.Text) {
		return Result{}, fmt.Errorf("telegram-harvest transcript file differs from its JSON response")
	}
	return Result{
		ContractVersion:   response.ContractVersion,
		ProfileID:         response.ProfileID,
		ValidationStatus:  response.ValidationStatus,
		Text:              response.Text,
		SpeechDetected:    response.SpeechDetected,
		Engine:            response.Engine,
		Backend:           response.Backend,
		FFmpeg:            response.FFmpeg,
		ModelColdStart:    response.ModelColdStart,
		SpeechGate:        response.SpeechGate,
		LongFormPrep:      response.LongFormPrep,
		LanguageDetection: response.LanguageDetection,
		LeadingOffset:     response.LeadingOffset,
		Diagnostics:       response.Diagnostics,
		Inference:         response.Inference,
		Total:             response.Total,
		MetalConfirmed:    response.MetalConfirmed,
	}, nil
}

func validateTranscriptSpeech(status string, speechDetected bool, text string) error {
	hasText := strings.TrimSpace(text) != ""
	switch status {
	case harvestValidationNoSpeech:
		if speechDetected || hasText {
			return fmt.Errorf("telegram-harvest no-speech result contains detected speech or transcript")
		}
		return nil
	case harvestValidationTranscribed, harvestValidationCoverage, harvestValidationFullCoverage, HarvestValidationUnconfirmed:
		// All recognized speech statuses require a real transcript.
	default:
		return fmt.Errorf("unsupported telegram-harvest transcript status %q", status)
	}
	if !hasText {
		return fmt.Errorf("telegram-harvest ASR returned no transcript for interview input")
	}
	if !speechDetected {
		return fmt.Errorf("telegram-harvest ASR returned a transcript without detected speech")
	}
	return nil
}

// ValidateRuntimeCheckResponse validates only the public Harvest contract.
// Model, accelerator, decode and VAD policy are owned and verified by Harvest.
func ValidateRuntimeCheckResponse(payload []byte, language string) error {
	var response struct {
		ContractVersion  int             `json:"contract_version"`
		Status           string          `json:"status"`
		ProfileID        string          `json:"profile_id"`
		ValidationStatus string          `json:"validation_status"`
		Backend          json.RawMessage `json:"backend"`
	}
	if err := json.Unmarshal(payload, &response); err != nil {
		return fmt.Errorf("decode telegram-harvest ASR check: %w: %s", err, compact(payload))
	}
	if err := validateHarvestContract(response.ContractVersion, response.Status, response.ProfileID, response.ValidationStatus, []string{harvestValidationRuntimeReady}, " check"); err != nil {
		return err
	}
	return validateRequestedLanguage(response.Backend, language)
}

func validateHarvestContract(contractVersion int, status, profileID, validationStatus string, expectedValidationStatuses []string, operation string) error {
	prefix := "telegram-harvest ASR" + operation
	if contractVersion != harvestContractVersion {
		return fmt.Errorf("unsupported %s contract %d", prefix, contractVersion)
	}
	if status != "ok" {
		return fmt.Errorf("%s returned status %q", prefix, status)
	}
	if profileID != harvestProfileID {
		return fmt.Errorf("%s returned profile %q, want %q", prefix, profileID, harvestProfileID)
	}
	for _, expected := range expectedValidationStatuses {
		if validationStatus == expected {
			return nil
		}
	}
	return fmt.Errorf("%s returned validation status %q, want one of %q", prefix, validationStatus, expectedValidationStatuses)
}

func compact(value []byte) string {
	text := strings.TrimSpace(strings.ReplaceAll(string(value), "\n", " "))
	if len(text) > 1000 {
		return text[len(text)-1000:]
	}
	return text
}
