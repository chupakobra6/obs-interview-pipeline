package processor

import (
	"slices"
	"strings"
	"testing"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
)

func TestCleanTranscriptKeepsSpeechAndMovesCoverageNotes(t *testing.T) {
	const noteOnly = "[00:00:00.010–00:00:00.999] Речь не подтверждена."
	const noteWithSpeech = "[00:00:02.000–00:00:03.000] Текст или его границы не удалось подтвердить."
	const firstParagraph = "[00:00:01.000] Речь не подтверждена."
	const wordsAfterNote = "42\n1. API v2 — [0, 7].\n\nПродолжение той же реплики."
	const secondParagraph = "[00:00:02.000] " + wordsAfterNote
	result := asr.Result{
		ValidationStatus: asr.HarvestValidationUnconfirmed,
		Text:             harvestCoverageHeading + "\n\n" + noteOnly + "\n\n" + firstParagraph + "\n\n" + noteWithSpeech + "\n" + wordsAfterNote + "\n",
		SpeechDetected:   true,
	}
	payload, notes, err := cleanTranscript(result)
	if err != nil {
		t.Fatal(err)
	}
	if want := firstParagraph + "\n\n" + secondParagraph + "\n"; string(payload) != want {
		t.Fatalf("transcript = %q, want %q", payload, want)
	}
	if want := []string{noteOnly, noteWithSpeech}; !slices.Equal(notes, want) {
		t.Fatalf("coverage notes = %v, want %v", notes, want)
	}
}

func TestCleanTranscriptRejectsInvalidCoverageProjections(t *testing.T) {
	for _, test := range []struct {
		text string
		want string
	}{
		{"10", "unrecognized Harvest speech coverage report"},
		{harvestCoverageHeading + "\n\n[00:00:00.000–00:00:01.000] Речь не подтверждена.", "no recognized words"},
		{harvestCoverageHeading + "\n\n[00:00:00.000] ...", "no recognized words"},
		{harvestCoverageHeading + "\n\n[00:00:00.000] ...\n[00:00:01.000]", "no recognized words"},
		{harvestCoverageHeading + "\n\n[00:00:00.000] ...\n[00:00:01.000–00:00:02.000] Речь не подтверждена.", "unexpected note"},
		{harvestCoverageHeading + "\n\nСлужебное сообщение.", "unrecognized paragraph"},
		{harvestCoverageHeading + "\n\n[00:00:00.000–00:00:01.000] Речь не подтверждена.\n\nСлужебное сообщение.", "unrecognized paragraph"},
	} {
		_, _, err := cleanTranscript(asr.Result{
			ValidationStatus: asr.HarvestValidationUnconfirmed,
			Text:             test.text,
			SpeechDetected:   true,
		})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("cleanTranscript(%q) error = %v, want %q", test.text, err, test.want)
		}
	}
}
