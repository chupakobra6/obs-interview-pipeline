package processor

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"

	"github.com/chupakobra6/obs-interview-pipeline/internal/asr"
)

const (
	speechOnlyTranscriptFormat = "speech-only-v1"
	harvestCoverageHeading     = "Расшифровка: покрытие речи не подтверждено. Для непроверенных мест указаны время и причина."
	noDetectedSpeech           = "_Речь не обнаружена._\n"
	harvestTimePattern         = `[0-9]{2,}:[0-9]{2}:[0-9]{2}\.[0-9]{3}`
)

// Harvest's report renderer uses a range only for a diagnostic line.
// Recognized text either follows that line or starts with a single timestamp.
var harvestCoverageNote = regexp.MustCompile(`^\[(` + harvestTimePattern + `)–` + harvestTimePattern + `\] .+$`)
var harvestSpeechTimestamp = regexp.MustCompile(`^\[` + harvestTimePattern + `\]( |$)`)

func cleanTranscript(result asr.Result) (payload []byte, coverageNotes []string, err error) {
	text := strings.TrimSpace(result.Text)
	if !result.SpeechDetected {
		return []byte(noDetectedSpeech), nil, nil
	}
	if result.ValidationStatus == asr.HarvestValidationUnconfirmed {
		text, coverageNotes, err = parseCoverageTranscript(text)
		if err != nil {
			return nil, nil, err
		}
		if err := verifyCoverageTranscript(text); err != nil {
			return nil, nil, err
		}
	}
	if text == "" {
		return nil, nil, fmt.Errorf("ASR reported speech but returned an empty transcript")
	}
	return []byte(text + "\n"), coverageNotes, nil
}

func parseCoverageTranscript(text string) (string, []string, error) {
	report, ok := strings.CutPrefix(strings.TrimSpace(text), harvestCoverageHeading+"\n\n")
	if !ok {
		return "", nil, fmt.Errorf("unrecognized Harvest speech coverage report")
	}
	var speech, notes []string
	continuingSpeech := false
	for _, paragraph := range strings.Split(report, "\n\n") {
		firstLine, words, _ := strings.Cut(paragraph, "\n")
		timestamp := harvestCoverageNote.FindStringSubmatch(firstLine)
		switch {
		case timestamp != nil:
			notes = append(notes, firstLine)
			continuingSpeech = words != ""
			if continuingSpeech {
				speech = append(speech, "["+timestamp[1]+"] "+words)
			}
		case harvestSpeechTimestamp.MatchString(firstLine), continuingSpeech:
			// A recognized segment may contain its own paragraph break.
			speech = append(speech, paragraph)
			continuingSpeech = true
		default:
			return "", nil, fmt.Errorf("unrecognized paragraph in Harvest speech coverage report; source kept")
		}
	}
	return strings.TrimSpace(strings.Join(speech, "\n\n")), notes, nil
}

func verifyCoverageTranscript(text string) error {
	text = strings.TrimSpace(text)
	firstLine, _, _ := strings.Cut(text, "\n")
	if text != "" && !harvestSpeechTimestamp.MatchString(firstLine) {
		return fmt.Errorf("invalid opening paragraph in published coverage transcript; source kept")
	}
	hasWords := false
	for _, line := range strings.Split(text, "\n") {
		if harvestCoverageNote.MatchString(line) {
			return fmt.Errorf("unexpected note in published coverage transcript; source kept")
		}
		words := harvestSpeechTimestamp.ReplaceAllString(line, "")
		if strings.ContainsFunc(words, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
			hasWords = true
		}
	}
	if !hasWords {
		return fmt.Errorf("ASR speech coverage report contains no recognized words; source kept")
	}
	return nil
}

func validateTranscript(path, title, format string, result asr.Result) error {
	var want []byte
	var err error
	switch format {
	case "":
		want, err = legacyTranscriptPayload(title, result)
	case speechOnlyTranscriptFormat:
		want, _, err = cleanTranscript(result)
	default:
		return fmt.Errorf("unsupported transcript format %q", format)
	}
	if err != nil {
		return err
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read existing transcript: %w", err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("existing transcript differs from its manifest")
	}
	return nil
}

func legacyTranscriptPayload(title string, result asr.Result) ([]byte, error) {
	text := strings.TrimSpace(result.Text)
	if !result.SpeechDetected {
		return []byte(transcriptHeader(title) + noDetectedSpeech), nil
	}
	if text == "" {
		return nil, fmt.Errorf("ASR reported speech but returned an empty transcript")
	}
	return []byte(transcriptHeader(title) + text + "\n"), nil
}

func transcriptHeader(title string) string {
	return "# Расшифровка: " + title + "\n\n"
}
