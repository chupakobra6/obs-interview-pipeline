package asr

import (
	"encoding/json"
	"fmt"
)

// On longer text, occasional words in the expected script must not hide a
// wholesale switch of script. This is intentionally not a language classifier.
const (
	minLettersForScriptShare = 200
	minExpectedScriptShare   = 0.10
)

type transcriptScripts struct {
	CyrillicLetters *int `json:"cyrillic_letters"`
	LatinLetters    *int `json:"latin_letters"`
	OtherLetters    *int `json:"other_letters"`
}

func validateRequestedLanguage(backendJSON json.RawMessage, language string) error {
	var backend struct {
		Language string `json:"language"`
	}
	if err := json.Unmarshal(backendJSON, &backend); err != nil {
		return fmt.Errorf("read ASR requested language: %w", err)
	}
	if backend.Language != language {
		return fmt.Errorf("ASR requested language is %q, want %q", backend.Language, language)
	}
	return nil
}

// ValidateLanguage checks the Harvest evidence saved with the transcript.
// The script check catches clearly incompatible text, not language or accuracy in general.
func (r Result) ValidateLanguage(language string) error {
	if r.ContractVersion != harvestContractVersion || r.ProfileID != harvestProfileID {
		return fmt.Errorf("ASR language evidence is not from Harvest contract %d with profile %q", harvestContractVersion, harvestProfileID)
	}
	if err := validateTranscriptSpeech(r.ValidationStatus, r.SpeechDetected, r.Text); err != nil {
		return err
	}
	if err := validateRequestedLanguage(r.Backend, language); err != nil {
		return err
	}
	if r.ValidationStatus == harvestValidationNoSpeech {
		return nil
	}
	var diagnostics struct {
		DecodingLanguage          string             `json:"decoding_language"`
		TranscriptScripts         *transcriptScripts `json:"transcript_scripts"`
		GroundedTranscriptScripts *transcriptScripts `json:"grounded_transcript_scripts"`
	}
	if err := json.Unmarshal(r.Diagnostics, &diagnostics); err != nil {
		return fmt.Errorf("read ASR language diagnostics: %w", err)
	}
	if language == "auto" {
		if diagnostics.DecodingLanguage == "" {
			return fmt.Errorf("ASR decoding language is missing for auto language selection")
		}
		return nil
	}
	if diagnostics.DecodingLanguage != language {
		return fmt.Errorf("ASR decoding language is %q, want %q", diagnostics.DecodingLanguage, language)
	}
	if err := diagnostics.TranscriptScripts.validate(language); err != nil {
		return err
	}
	if r.ValidationStatus == HarvestValidationUnconfirmed {
		if err := diagnostics.GroundedTranscriptScripts.validate(language); err != nil {
			return fmt.Errorf("ASR words supported by detected speech: %w", err)
		}
	}
	return nil
}

func (scripts *transcriptScripts) validate(language string) error {
	if scripts == nil || scripts.CyrillicLetters == nil || scripts.LatinLetters == nil || scripts.OtherLetters == nil {
		return fmt.Errorf("ASR transcript script evidence is missing")
	}
	cyrillic, latin, other := *scripts.CyrillicLetters, *scripts.LatinLetters, *scripts.OtherLetters
	if cyrillic < 0 || latin < 0 || other < 0 {
		return fmt.Errorf("ASR transcript script counts are invalid")
	}
	switch {
	case language == "ru":
		return validateScriptShare("Cyrillic", language, cyrillic, latin, other)
	case language == "en":
		return validateScriptShare("Latin script", language, latin, cyrillic, other)
	}
	return nil
}

func validateScriptShare(script, language string, expected, alternate, other int) error {
	total := float64(expected) + float64(alternate) + float64(other)
	if expected == 0 && total > 0 {
		return fmt.Errorf("ASR transcript has letters but no %s for transcription_language=%s", script, language)
	}
	if total >= minLettersForScriptShare && float64(expected)/total < minExpectedScriptShare {
		return fmt.Errorf("ASR transcript has only %.1f%% %s letters for transcription_language=%s", 100*float64(expected)/total, script, language)
	}
	return nil
}
