package asr

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateLanguageRequiresMatchingHarvestEvidence(t *testing.T) {
	mixed := `{"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":120,"latin_letters":250,"other_letters":0}}`
	for _, test := range []struct {
		name        string
		language    string
		requested   string
		diagnostics string
		wantErr     string
	}{
		{"Russian with technical English", "ru", "ru", mixed, ""},
		{"legacy auto for Russian", "ru", "auto", mixed, "requested language"},
		{"legacy without decoder evidence", "ru", "ru", `{"detected_language":"russian"}`, "decoding language"},
		{"wrong decoder", "ru", "ru", `{"decoding_language":"en"}`, "decoding language"},
		{"missing scripts", "ru", "ru", `{"decoding_language":"ru","transcript_scripts":{}}`, "script evidence"},
		{"Latin without Cyrillic", "ru", "ru", `{"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":0,"latin_letters":22,"other_letters":0}}`, "no Cyrillic"},
		{"Russian word in a largely English transcript", "ru", "ru", `{"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":2,"latin_letters":7000,"other_letters":0}}`, "only 0.0% Cyrillic"},
		{"mostly English with several Russian phrases", "ru", "ru", `{"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":635,"latin_letters":6967,"other_letters":0}}`, "only 8.4% Cyrillic"},
		{"short technical phrase", "ru", "ru", `{"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":2,"latin_letters":58,"other_letters":0}}`, ""},
		{"other script without Cyrillic", "ru", "ru", `{"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":0,"latin_letters":0,"other_letters":4}}`, "no Cyrillic"},
		{"digits", "ru", "ru", `{"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":0,"latin_letters":0,"other_letters":0}}`, ""},
		{"explicit English", "en", "en", `{"decoding_language":"en","transcript_scripts":{"cyrillic_letters":0,"latin_letters":32,"other_letters":0}}`, ""},
		{"explicit auto", "auto", "auto", `{"decoding_language":"auto"}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := Result{
				ContractVersion: harvestContractVersion, ProfileID: harvestProfileID,
				ValidationStatus: harvestValidationTranscribed, SpeechDetected: true, Text: "Transcript fixture.",
				Backend: json.RawMessage(`{"language":"` + test.requested + `"}`), Diagnostics: json.RawMessage(test.diagnostics),
			}
			err := result.ValidateLanguage(test.language)
			if (err != nil) != (test.wantErr != "") || err != nil && !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("ValidateLanguage() = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestValidateLanguageAllowsSilenceWithoutDecoding(t *testing.T) {
	result := Result{
		ContractVersion: harvestContractVersion, ProfileID: harvestProfileID,
		ValidationStatus: harvestValidationNoSpeech,
		Backend:          json.RawMessage(`{"language":"ru"}`),
	}
	if err := result.ValidateLanguage("ru"); err != nil {
		t.Fatal(err)
	}
	result.Text = "Речь"
	if err := result.ValidateLanguage("ru"); err == nil {
		t.Fatal("no-speech status hid contradictory transcript")
	}
}

func TestValidateLanguageSeparatelyChecksGroundedWordsInUnconfirmedReport(t *testing.T) {
	result := Result{
		ContractVersion: harvestContractVersion, ProfileID: harvestProfileID,
		ValidationStatus: HarvestValidationUnconfirmed, SpeechDetected: true,
		Text: "Transcript fixture.", Backend: json.RawMessage(`{"language":"ru"}`),
	}
	const visible = `"decoding_language":"ru","transcript_scripts":{"cyrillic_letters":1900,"latin_letters":7000,"other_letters":0}`
	for _, diagnostics := range []string{
		`{` + visible + `}`,
		`{` + visible + `,"grounded_transcript_scripts":{"cyrillic_letters":2,"latin_letters":7000,"other_letters":0}}`,
	} {
		result.Diagnostics = json.RawMessage(diagnostics)
		if err := result.ValidateLanguage("ru"); err == nil || !strings.Contains(err.Error(), "words supported by detected speech") {
			t.Fatalf("accepted unconfirmed report without compatible grounded text: %v", err)
		}
	}
	result.Diagnostics = json.RawMessage(`{` + visible + `,"grounded_transcript_scripts":{"cyrillic_letters":1700,"latin_letters":420,"other_letters":0}}`)
	if err := result.ValidateLanguage("ru"); err != nil {
		t.Fatal(err)
	}
}
