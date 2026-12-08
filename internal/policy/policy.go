package policy

import (
	"fmt"
)

const (
	AudioPreserve = "preserve"
	AudioMerge    = "merge"
)

type Options struct {
	DeleteSource   bool   `json:"delete_source"`
	AudioMode      string `json:"audio_mode"`
	TranscriptOnly bool   `json:"transcript_only,omitempty"`
}

func (o Options) Validate() error {
	if o.TranscriptOnly {
		// An empty audio mode also makes old workers reject these jobs
		// rather than fall back to their less strict deletion policy.
		if !o.DeleteSource || o.AudioMode != "" {
			return fmt.Errorf("transcript-only mode requires source deletion and does not take an audio mode")
		}
		return nil
	}
	switch o.AudioMode {
	case AudioPreserve, AudioMerge:
		return nil
	default:
		return fmt.Errorf("audio mode must be %q or %q", AudioPreserve, AudioMerge)
	}
}
