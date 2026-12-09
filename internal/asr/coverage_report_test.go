package asr

import "testing"

func TestCoverageReportRequiresSpeechAndEvidence(t *testing.T) {
	valid := Result{ContractVersion: 4, ProfileID: harvestProfileID, ValidationStatus: HarvestValidationUnconfirmed,
		SpeechDetected: true, Text: "[Непроверенный участок]", Diagnostics: []byte(`{"source_audio_duration_seconds":4,"speech_coverage_unconfirmed":true}`)}
	for _, row := range []struct {
		name string
		edit func(*Result)
		ok   bool
	}{
		{"partial with evidence", func(*Result) {}, true},
		{"no speech", func(r *Result) { r.SpeechDetected = false }, false},
		{"empty text", func(r *Result) { r.Text = " " }, false},
		{"missing evidence", func(r *Result) { r.Diagnostics = []byte(`{"source_audio_duration_seconds":4}`) }, false},
		{"wrong status", func(r *Result) { r.ValidationStatus = harvestValidationCoverage }, false},
		{"wrong contract", func(r *Result) { r.ContractVersion = 3 }, false},
		{"missing duration", func(r *Result) { r.Diagnostics = []byte(`{"speech_coverage_unconfirmed":true}`) }, false},
		{"contradictory status", func(r *Result) { r.ValidationStatus = harvestValidationFullCoverage }, false},
		{"confirmed", func(r *Result) {
			r.ValidationStatus = harvestValidationFullCoverage
			r.Diagnostics = []byte(`{"source_audio_duration_seconds":4}`)
		}, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			result := valid
			row.edit(&result)
			duration, err := result.CoverageReportDuration()
			if (err == nil) != row.ok || row.ok && duration != 4 {
				t.Fatalf("duration = %v, error = %v", duration, err)
			}
		})
	}
}
