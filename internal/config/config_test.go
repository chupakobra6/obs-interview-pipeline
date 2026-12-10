package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadForInstallMigratesLegacyWhisperConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := `{
  "allowed_input_dir": "/tmp/input",
  "output_dir": "/tmp/output",
  "state_dir": "/tmp/state",
  "ffmpeg_command": "/tmp/ffmpeg",
  "ffprobe_command": "/tmp/ffprobe",
  "whisper_server_command": "/tmp/whisper-server",
  "whisper_model_path": "/tmp/model.bin",
  "whisper_gate_command": "/tmp/gate",
  "whisper_gate_model_path": "/tmp/gate.bin",
  "output_width": 1512,
  "output_height": 982,
  "output_fps": 30,
  "video_quality": 55,
  "delete_source_on_success": true,
  "notifications": true
}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadForInstall(path, Default(dir))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != CurrentVersion {
		t.Fatalf("migration lost settings: %+v", cfg)
	}
	if cfg.AudioBitrateKbps != 96 || cfg.MaxOutputSizePercent != 80 {
		t.Fatalf("migration did not apply audio bitrate: %+v", cfg)
	}
	if cfg.PromptCommand != filepath.Join(dir, "Library", "Application Support", AppDirName, "OBS Interview Prompt.app", "Contents", "MacOS", "obs-interview-prompt") {
		t.Fatalf("migration did not install prompt command: %s", cfg.PromptCommand)
	}
	if cfg.TelegramHarvestRoot != filepath.Join(dir, "projects", "telegram-harvest") {
		t.Fatalf("unexpected Harvest root: %s", cfg.TelegramHarvestRoot)
	}
	if cfg.TranscriptionLanguage != "ru" {
		t.Fatalf("language after migration = %q, want ru", cfg.TranscriptionLanguage)
	}
	if cfg.SobesTechInputDir != filepath.Join(dir, "Library", "Application Support", "com.pers0na2.identityproxy", "interview_recordings") || cfg.SobesTechSettleSeconds != DefaultSobesTechSettleSecs {
		t.Fatalf("migration did not apply SobesTech defaults: %+v", cfg)
	}
	if err := Write(path, cfg); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), "whisper_server_command") {
		t.Fatalf("legacy key survived migration:\n%s", payload)
	}
	if strings.Contains(string(payload), "video_quality") {
		t.Fatalf("replaced quality setting survived migration:\n%s", payload)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("load migrated config: %v", err)
	}
}

func TestLanguageMigrationPreservesCustomPathsAndCurrentPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := []byte(`{"version":6,"notifier_command":"/tmp/custom-notifier","prompt_command":"/tmp/custom-prompt"}`)
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadForInstall(path, Default(dir))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TranscriptionLanguage != "ru" || cfg.NotifierCommand != "/tmp/custom-notifier" || cfg.PromptCommand != "/tmp/custom-prompt" {
		t.Fatalf("migration did not preserve paths or apply language: %+v", cfg)
	}
	for _, language := range []string{"en", "auto"} {
		cfg.TranscriptionLanguage = language
		if err := Write(path, cfg); err != nil {
			t.Fatal(err)
		}
		installed, err := LoadForInstall(path, Default(dir))
		if err != nil || installed.TranscriptionLanguage != language {
			t.Fatalf("reinstall lost language %q: %+v, %v", language, installed, err)
		}
	}
	cfg.TranscriptionLanguage = "unknown"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "transcription_language") {
		t.Fatalf("invalid language was accepted: %v", err)
	}
}

func TestLoadRejectsUnknownConfigKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := Default(dir)
	if err := Write(path, cfg); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	payload = []byte(strings.Replace(string(payload), "\n}", ",\n  \"stale_key\": true\n}", 1))
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unexpected error: %v", err)
	}
}
