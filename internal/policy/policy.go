package policy

import (
	"fmt"
)

const (
	AudioPreserve = "preserve"
	AudioMerge    = "merge"
)

type Options struct {
	DeleteSource         bool   `json:"delete_source"`
	AudioMode            string `json:"audio_mode"`
	TranscriptOnly       bool   `json:"transcript_only,omitempty"`
	FrameIntervalSeconds int    `json:"frame_interval_seconds,omitempty"`
}

func (o Options) WithoutVideo() bool {
	return o.TranscriptOnly || o.FrameIntervalSeconds != 0
}

func (o Options) Validate() error {
	if o.FrameIntervalSeconds != 0 {
		if o.FrameIntervalSeconds != 10 && o.FrameIntervalSeconds != 30 {
			return fmt.Errorf("frame interval must be 10 or 30 seconds")
		}
		if o.TranscriptOnly || !o.DeleteSource || o.AudioMode != "" {
			return fmt.Errorf("frames-and-transcript requires moving the source to Trash and does not take transcript-only or audio settings")
		}
		return nil
	}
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
