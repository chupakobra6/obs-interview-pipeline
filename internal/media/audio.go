package media

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/process"
)

const (
	AudioVerificationVersion     = 2
	AudioVerificationAlgorithm   = "pcm-48k-stereo-window-v2"
	audioRate                    = 48000
	audioWindowMilliseconds      = 200
	audioWindowFrames            = audioRate * audioWindowMilliseconds / 1000
	audioActiveRMS               = 0.00031622776601683794 // -70 dBFS.
	audioMinimumCorrelation      = 0.85
	audioDurationToleranceFrames = 7200 // AAC padding and resampling: 150 ms.
	MaxAudioTracks               = 16
)

// AudioQualityError reports a decoded signal mismatch that a higher AAC bitrate
// may resolve. Duration, decode, identity and hash failures never use this type.
// A retry must still pass the same complete PCM comparison before publication.
type AudioQualityError struct {
	AtSeconds float64
	Channel   int
	Metric    string
	Value     float64
}

func (e *AudioQualityError) Error() string {
	if e.Metric == "energy" {
		return fmt.Sprintf("audio energy lost/changed at %.3fs channel %d (ratio %.3f)", e.AtSeconds, e.Channel, e.Value)
	}
	return fmt.Sprintf("audio content differs at %.3fs channel %d (correlation %.3f)", e.AtSeconds, e.Channel, e.Value)
}

// AudioVerification records a complete content comparison and binds it to the
// exact source and output bytes. Sample counts are stereo frames, not interleaved
// values. For a trim, SourceSamples covers the comparison interval, while
// OriginalSourceSamples records how far each original decoder ran to EOF.
type AudioVerification struct {
	Version                int     `json:"version"`
	Algorithm              string  `json:"algorithm"`
	Complete               bool    `json:"complete"`
	Merge                  bool    `json:"merge"`
	MonoCompatible         bool    `json:"mono_compatible,omitempty"`
	SourceTracks           int     `json:"source_tracks"`
	OutputTracks           int     `json:"output_tracks"`
	SampleRate             int     `json:"sample_rate"`
	WindowMilliseconds     int     `json:"window_milliseconds"`
	Windows                int     `json:"windows"`
	ActiveWindows          int     `json:"active_windows"`
	MinimumDurationSeconds float64 `json:"minimum_duration_seconds"`
	MinimumCorrelation     float64 `json:"minimum_correlation"`
	SourceSamples          []int64 `json:"source_samples"`
	OutputSamples          []int64 `json:"output_samples"`
	SourceSHA256           string  `json:"source_sha256"`
	OutputSHA256           string  `json:"output_sha256"`

	RetainedRange         *EdgeRange `json:"retained_range,omitempty"`
	OriginalSourceSamples []int64    `json:"original_source_samples,omitempty"`
}

// ValidateRange ties the PCM evidence to the exact edit being published.
func (v AudioVerification) ValidateRange(edge EdgeRange) error {
	if err := v.validateProof(); err != nil {
		return err
	}
	if err := edge.Validate(); err != nil {
		return err
	}
	if (!edge.Trimmed() && v.RetainedRange == nil) || (v.RetainedRange != nil && *v.RetainedRange == edge) {
		return nil
	}
	return fmt.Errorf("audio verification did not prove the requested retained range")
}

// ValidateOutput rejects incomplete/obsolete evidence and changed output files.
func (v AudioVerification) ValidateOutput(ctx context.Context, path string) error {
	if err := v.validateProof(); err != nil {
		return err
	}
	digest, err := FileSHA256(ctx, path)
	if err != nil {
		return err
	}
	if digest != v.OutputSHA256 {
		return fmt.Errorf("audio verification output SHA256 mismatch")
	}
	return nil
}

// ValidateSource requires the exact source bytes used for content verification.
func (v AudioVerification) ValidateSource(ctx context.Context, path string) error {
	if err := v.validateProof(); err != nil {
		return err
	}
	digest, err := FileSHA256(ctx, path)
	if err != nil {
		return err
	}
	if digest != v.SourceSHA256 {
		return fmt.Errorf("audio verification source SHA256 mismatch")
	}
	return nil
}

// TranscriptionDuration requires proof that all source tracks reached the ASR mix.
func (v AudioVerification) TranscriptionDuration(sourceTracks int) (float64, error) {
	if err := v.validateTranscriptionMix(sourceTracks); err != nil {
		return 0, err
	}
	if v.ActiveWindows == 0 {
		return 0, fmt.Errorf("audio verification did not prove an active, mono-compatible mix of all source tracks")
	}
	return float64(v.OutputSamples[0]) / audioRate, nil
}

// ValidateSilentTranscriptionMix checks the complete PCM comparison. A
// separate native-channel decode must prove exact silence before ASR can be skipped.
func (v AudioVerification) ValidateSilentTranscriptionMix(sourceTracks int) error {
	if err := v.validateTranscriptionMix(sourceTracks); err != nil {
		return err
	}
	if v.ActiveWindows != 0 {
		return fmt.Errorf("audio verification found active audio")
	}
	return nil
}

func (v AudioVerification) validateTranscriptionMix(sourceTracks int) error {
	if err := v.validateProof(); err != nil {
		return err
	}
	if !v.Merge || !v.MonoCompatible || v.SourceTracks != sourceTracks || v.RetainedRange != nil {
		return fmt.Errorf("audio verification did not prove a full mono-compatible mix of all source tracks")
	}
	return nil
}

func (v AudioVerification) validateProof() error {
	if v.Version != AudioVerificationVersion || v.Algorithm != AudioVerificationAlgorithm || !v.Complete || v.SampleRate != audioRate || v.WindowMilliseconds != audioWindowMilliseconds {
		return fmt.Errorf("missing, incomplete or unsupported audio verification")
	}
	if v.SourceTracks < 1 || v.SourceTracks > MaxAudioTracks || v.OutputTracks < 1 || len(v.SourceSamples) != v.SourceTracks || len(v.OutputSamples) != v.OutputTracks || (v.Merge && v.OutputTracks != 1) || (!v.Merge && v.OutputTracks != v.SourceTracks) {
		return fmt.Errorf("invalid audio verification track coverage")
	}
	if v.RetainedRange != nil {
		edge := *v.RetainedRange
		if !edge.Trimmed() || edge.Validate() != nil || edge.SourceSHA256 != v.SourceSHA256 || len(v.OriginalSourceSamples) != v.SourceTracks {
			return fmt.Errorf("invalid audio retained range evidence")
		}
		start, end := edge.AudioFrames()
		if end != 0 && end <= start {
			return fmt.Errorf("empty audio retained range")
		}
		for i, decoded := range v.OriginalSourceSamples {
			if decoded <= start {
				return fmt.Errorf("empty audio retained range for source track %d", i)
			}
			if end != 0 && end-decoded > audioDurationToleranceFrames {
				return fmt.Errorf("source track %d ended before audio retained range end", i)
			}
			retained := decoded
			if end != 0 {
				retained = min(retained, end)
			}
			if retained-start != v.SourceSamples[i] {
				return fmt.Errorf("incomplete audio retained range for source track %d", i)
			}
		}
	} else if len(v.OriginalSourceSamples) != 0 {
		return fmt.Errorf("unexpected audio retained range evidence")
	}
	minFrames := int64(math.MaxInt64)
	for _, n := range v.SourceSamples {
		if n <= 0 {
			return fmt.Errorf("empty source audio decode")
		}
		minFrames = min(minFrames, n)
	}
	for _, n := range v.OutputSamples {
		if n <= 0 {
			return fmt.Errorf("empty output audio decode")
		}
	}
	expectedWindows := 0
	if v.Merge {
		longest := int64(0)
		for _, n := range v.SourceSamples {
			longest = max(longest, n)
		}
		if absAudioFrames(longest-v.OutputSamples[0]) > audioDurationToleranceFrames {
			return fmt.Errorf("incomplete merged audio duration")
		}
		expectedWindows = audioWindowCount(max(longest, v.OutputSamples[0]))
	} else {
		for i, n := range v.SourceSamples {
			if absAudioFrames(n-v.OutputSamples[i]) > audioDurationToleranceFrames {
				return fmt.Errorf("incomplete audio track %d duration", i)
			}
			expectedWindows += audioWindowCount(max(n, v.OutputSamples[i]))
		}
	}
	if v.Windows != expectedWindows || v.Windows < 1 || v.ActiveWindows < 0 || v.ActiveWindows > v.Windows || !finiteAudio(v.MinimumDurationSeconds) || math.Abs(v.MinimumDurationSeconds-float64(minFrames)/audioRate) > 1.0/audioRate || !finiteAudio(v.MinimumCorrelation) || v.MinimumCorrelation < audioMinimumCorrelation || v.MinimumCorrelation > 1 {
		return fmt.Errorf("invalid audio verification window/content coverage")
	}
	for _, value := range []string{v.SourceSHA256, v.OutputSHA256} {
		digest, err := hex.DecodeString(value)
		if err != nil || len(digest) != sha256.Size || strings.ToLower(value) != value {
			return fmt.Errorf("invalid audio verification SHA256")
		}
	}
	return nil
}

// VerifyAudio decodes every input and output audio track to EOF. Merge references
// are summed here, independently of the encoder's mixing filter. Memory is
// bounded by 200 ms PCM blocks; keep uses two processes, merge at most 17.
func VerifyAudio(ctx context.Context, ffmpeg, input, output string, source, outputProbe Probe, merge bool) (AudioVerification, error) {
	return verifyAudio(ctx, ffmpeg, input, output, source, outputProbe, merge, false, EdgeRange{})
}

// VerifyAudioRange compares the final audio directly with the retained PCM
// from the original recording. The encoder's trim filter is not used as evidence.
func VerifyAudioRange(ctx context.Context, ffmpeg, input, output string, source, outputProbe Probe, merge bool, edge EdgeRange) (AudioVerification, error) {
	if err := edge.Validate(); err != nil {
		return AudioVerification{}, err
	}
	return verifyAudio(ctx, ffmpeg, input, output, source, outputProbe, merge, false, edge)
}

func VerifyTranscriptionMix(ctx context.Context, ffmpeg, input, output string, source, outputProbe Probe) (AudioVerification, error) {
	return verifyAudio(ctx, ffmpeg, input, output, source, outputProbe, true, true, EdgeRange{})
}

// AudioFrames returns the first retained stereo frame and the first dropped one.
// An end of zero preserves the original decoder tail, including codec padding.
func (r EdgeRange) AudioFrames() (start, end int64) {
	start = audioFrameAt(r.Start)
	if r.End != r.SourceDuration {
		end = audioFrameAt(r.End)
	}
	return start, end
}

func audioFrameAt(at time.Duration) int64 {
	seconds, remainder := at/time.Second, at%time.Second
	return int64(seconds)*audioRate + int64((remainder*audioRate+time.Second-1)/time.Second)
}

func verifyAudio(ctx context.Context, ffmpeg, input, output string, source, outputProbe Probe, merge, checkMono bool, edge EdgeRange) (AudioVerification, error) {
	v := AudioVerification{Version: AudioVerificationVersion, Algorithm: AudioVerificationAlgorithm, Merge: merge, SourceTracks: source.AudioCount(), OutputTracks: outputProbe.AudioCount(), SampleRate: audioRate, WindowMilliseconds: audioWindowMilliseconds, MinimumCorrelation: 1}
	if v.SourceTracks < 1 || v.SourceTracks > MaxAudioTracks || (!merge && v.SourceTracks != v.OutputTracks) || (merge && v.OutputTracks != 1) {
		return v, fmt.Errorf("unsupported audio verification track counts")
	}
	for _, p := range []Probe{source, outputProbe} {
		for _, s := range p.Audios() {
			if s.Channels != 1 && s.Channels != 2 {
				return v, fmt.Errorf("audio stream %d has unsupported channel count %d", s.Index, s.Channels)
			}
		}
	}
	before, err := os.Stat(output)
	if err != nil {
		return v, err
	}
	if !before.Mode().IsRegular() {
		return v, fmt.Errorf("audio output is not a regular file")
	}
	v.SourceSHA256, err = FileSHA256(ctx, input)
	if err != nil {
		return v, err
	}
	var sourceStart, outputStart float64
	if edge.Trimmed() {
		if v.SourceSHA256 != edge.SourceSHA256 {
			return v, fmt.Errorf("audio retained range source SHA256 mismatch")
		}
		start, end := edge.AudioFrames()
		if end != 0 && end <= start {
			return v, fmt.Errorf("empty audio retained range")
		}
		v.RetainedRange = &edge
		v.OriginalSourceSamples = make([]int64, v.SourceTracks)
		sourceStart = audioFormatStart(source)
		outputStart = audioFormatStart(outputProbe)
	}
	v.OutputSHA256, err = FileSHA256(ctx, output)
	if err != nil {
		return v, err
	}
	v.SourceSamples = make([]int64, v.SourceTracks)
	v.OutputSamples = make([]int64, v.OutputTracks)
	if merge {
		err = verifyAudioGroup(ctx, ffmpeg, input, output, source.Audios(), outputProbe.Audios()[0], sourceStart, outputStart, &v, 0, checkMono)
	} else {
		for i, s := range source.Audios() {
			if err = verifyAudioGroup(ctx, ffmpeg, input, output, []Stream{s}, outputProbe.Audios()[i], sourceStart, outputStart, &v, i, false); err != nil {
				break
			}
		}
	}
	comparisonErr := err
	minFrames := v.SourceSamples[0]
	for _, n := range v.SourceSamples {
		minFrames = min(minFrames, n)
	}
	v.MinimumDurationSeconds = float64(minFrames) / audioRate
	outputDigest, err := FileSHA256(ctx, output)
	if err != nil {
		return v, err
	}
	if outputDigest != v.OutputSHA256 {
		return v, fmt.Errorf("audio output changed during verification (SHA256 mismatch)")
	}
	after, err := os.Stat(output)
	if err != nil {
		return v, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return v, fmt.Errorf("audio output changed during verification")
	}
	sourceDigest, err := FileSHA256(ctx, input)
	if err != nil {
		return v, err
	}
	if sourceDigest != v.SourceSHA256 {
		return v, fmt.Errorf("audio source changed during verification (SHA256 mismatch)")
	}
	// A codec-quality retry must never hide source/output mutation. Check the
	// byte identities even when the signal comparison stopped at a mismatch.
	if comparisonErr != nil {
		return v, comparisonErr
	}
	v.Complete = true
	v.MonoCompatible = checkMono
	if err = v.validateProof(); err != nil {
		v.Complete = false
		return v, err
	}
	return v, nil
}

func audioFormatStart(probe Probe) float64 {
	start, err := strconv.ParseFloat(probe.Format.StartTime, 64)
	if err != nil || !finiteAudio(start) {
		return 0
	}
	return start
}

func verifyAudioGroup(ctx context.Context, ffmpeg, input, output string, sources []Stream, out Stream, sourceStart, outputStart float64, v *AudioVerification, index int, checkMono bool) error {
	groupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	decoders := make([]*audioDecoder, 0, len(sources)+1)
	defer func() {
		cancel()
		for _, d := range decoders {
			d.close()
		}
	}()
	var start, end int64
	startDecoder := startAudioDecoder
	trimmed := v.RetainedRange != nil
	if trimmed {
		start, end = v.RetainedRange.AudioFrames()
		startDecoder = startTimelineAudioDecoder
	}
	strictDecode := checkMono || trimmed
	for _, s := range sources {
		d, err := startDecoder(groupCtx, ffmpeg, input, s.Index)
		if err != nil {
			return err
		}
		decoders = append(decoders, d)
		if start != 0 {
			if err = d.discardSilenceUntil(start); err != nil {
				return fmt.Errorf("source audio stream %d before retained range: %w", s.Index, err)
			}
		}
	}
	d, err := startDecoder(groupCtx, ffmpeg, output, out.Index)
	if err != nil {
		return err
	}
	decoders = append(decoders, d)
	reference := make([]float64, audioWindowFrames*2)
	actual := make([]float64, audioWindowFrames*2)
	for window := 0; ; window++ {
		if err := groupCtx.Err(); err != nil {
			return err
		}
		clear(reference)
		clear(actual)
		longest := 0
		var strongestChannelEnergy [2]float64
		for i, dec := range decoders[:len(sources)] {
			samples, err := dec.readRetainedBlock(end)
			if err != nil {
				return fmt.Errorf("source audio stream %d: %w", sources[i].Index, err)
			}
			n := len(samples)
			longest = max(longest, n)
			sourceIndex := index
			if v.Merge {
				sourceIndex = i
			}
			v.SourceSamples[sourceIndex] += int64(n / 2)
			if dec.done {
				if err := dec.validateEOF("source", sources[i], sourceStart, strictDecode); err != nil {
					return err
				}
				if end != 0 && end-dec.frames > audioDurationToleranceFrames {
					return fmt.Errorf("source audio stream %d decoded end %.3fs is before retained range end %.3fs", sources[i].Index, float64(dec.frames)/audioRate, float64(end)/audioRate)
				}
			}
			for channel := 0; channel < 2; channel++ {
				energy := 0.0
				for j := channel; j < n; j += 2 {
					energy += samples[j] * samples[j]
				}
				strongestChannelEnergy[channel] = math.Max(strongestChannelEnergy[channel], energy)
			}
			for j, s := range samples {
				reference[j] += s / float64(len(sources))
			}
		}
		sourceEmpty := longest == 0
		samples, err := d.readBlock()
		if err != nil {
			return fmt.Errorf("output audio stream %d: %w", out.Index, err)
		}
		v.OutputSamples[index] += int64(len(samples) / 2)
		if d.done {
			if err := d.validateEOF("output", out, outputStart, strictDecode); err != nil {
				return err
			}
		}
		copy(actual, samples)
		longest = max(longest, len(samples))
		if longest == 0 {
			break
		}
		v.Windows++
		ref := reference[:longest]
		got := actual[:longest]
		activeThreshold := audioActiveRMS / float64(len(sources))
		active := false
		for channel := 0; channel < 2; channel++ {
			refRMS := audioChannelRMS(ref, channel)
			outputRMS := audioChannelRMS(got, channel)
			strongestRMS := math.Sqrt(strongestChannelEnergy[channel] / float64(longest/2))
			if v.Merge && strongestRMS > audioActiveRMS && refRMS < strongestRMS/float64(len(sources))*0.05 {
				return fmt.Errorf("audio merge cancellation at %.3fs channel %d", float64(window*audioWindowMilliseconds)/1000, channel)
			}
			if refRMS <= activeThreshold {
				// Короткий хвост AAC после EOF не считается добавленным звуком.
				if (!sourceEmpty || longest/2 > audioDurationToleranceFrames) && outputRMS > math.Max(audioActiveRMS*3, refRMS*4) {
					return fmt.Errorf("unexpected audio during source silence at %.3fs channel %d", float64(window*audioWindowMilliseconds)/1000, channel)
				}
				continue
			}
			active = true
			ratio := outputRMS / refRMS
			if ratio < 0.5 || ratio > 2 {
				return &AudioQualityError{AtSeconds: float64(window*audioWindowMilliseconds) / 1000, Channel: channel, Metric: "energy", Value: ratio}
			}
			corr := audioAlignedCorrelation(ref, got, channel)
			v.MinimumCorrelation = math.Min(v.MinimumCorrelation, corr)
			if corr < audioMinimumCorrelation {
				return &AudioQualityError{AtSeconds: float64(window*audioWindowMilliseconds) / 1000, Channel: channel, Metric: "correlation", Value: corr}
			}
		}
		if active {
			if checkMono && monoCancellation(got, activeThreshold) {
				return fmt.Errorf("ASR downmix would cancel active audio at %.3fs", float64(window*audioWindowMilliseconds)/1000)
			}
			v.ActiveWindows++
		}
	}
	if trimmed {
		for i, dec := range decoders[:len(sources)] {
			// Recheck the discarded suffix for digital silence and make sure
			// the original decoder reached EOF, not just the end of the cut.
			if err := dec.discardSilenceUntil(0); err != nil {
				return fmt.Errorf("source audio stream %d after retained range: %w", sources[i].Index, err)
			}
			if err := dec.validateEOF("source", sources[i], sourceStart, strictDecode); err != nil {
				return err
			}
			sourceIndex := index
			if v.Merge {
				sourceIndex = i
			}
			v.OriginalSourceSamples[sourceIndex] = dec.frames
		}
	}
	return nil
}

// Whisper reads stereo as mono. Reject active windows in which that fold
// would suppress most of the stronger channel (for example, inverted stereo).
func monoCancellation(samples []float64, activeThreshold float64) bool {
	strongest := math.Max(audioChannelRMS(samples, 0), audioChannelRMS(samples, 1))
	if strongest <= activeThreshold {
		return false
	}
	var sum float64
	for i := 0; i < len(samples); i += 2 {
		mono := (samples[i] + samples[i+1]) / 2
		sum += mono * mono
	}
	return math.Sqrt(sum/float64(len(samples)/2)) < strongest*0.25
}

func audioChannelRMS(samples []float64, channel int) float64 {
	sum := 0.0
	n := 0
	for i := channel; i < len(samples); i += 2 {
		sum += samples[i] * samples[i]
		n++
	}
	if n == 0 {
		return 0
	}
	return math.Sqrt(sum / float64(n))
}

// Поиск лага использует не более 1024 точек на гипотезу. Решение всегда
// подтверждается на всех PCM-сэмплах, чтобы разреженная выборка не скрыла потерю.
func audioAlignedCorrelation(a, b []float64, channel int) float64 {
	corr := audioCorrelation(a, b, channel, 0)
	if corr >= audioMinimumCorrelation {
		return corr
	}
	stride := max(1, ((len(a)/2)+1023)/1024)
	bestLag, bestScore := 0, -2.0
	for lag := -audioRate / 50; lag <= audioRate/50; lag++ {
		score := audioCorrelationStep(a, b, channel, lag, stride)
		if score > bestScore {
			bestLag, bestScore = lag, score
		}
	}
	return math.Max(corr, audioCorrelation(a, b, channel, bestLag))
}
func audioCorrelation(a, b []float64, channel, lag int) float64 {
	return audioCorrelationStep(a, b, channel, lag, 1)
}
func audioCorrelationStep(a, b []float64, channel, lag, stride int) float64 {
	dot, aa, bb := 0.0, 0.0, 0.0
	for i := channel; i < len(a); i += 2 * stride {
		j := i + lag*2
		if j < 0 || j >= len(b) {
			continue
		}
		x, y := a[i], b[j]
		dot += x * y
		aa += x * x
		bb += y * y
	}
	if aa == 0 || bb == 0 {
		return 0
	}
	return math.Max(-1, math.Min(1, dot/math.Sqrt(aa*bb)))
}
func finiteAudio(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }
func absAudioFrames(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
func audioWindowCount(n int64) int { return int((n + audioWindowFrames - 1) / audioWindowFrames) }

// Keep only the final diagnostic bytes, even when a decoder emits unbounded stderr.
type audioStderr struct{ data []byte }

func (b *audioStderr) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= 8192 {
		b.data = append(b.data[:0], p[len(p)-8192:]...)
	} else {
		if extra := len(b.data) + len(p) - 8192; extra > 0 {
			b.data = b.data[extra:]
		}
		b.data = append(b.data, p...)
	}
	return n, nil
}

type audioDecoder struct {
	cmd      *exec.Cmd
	group    *process.Group
	pipe     *os.File
	stopRead func() bool
	waitDone chan struct{}
	waitErr  error
	readMu   sync.Mutex
	reading  bool
	stderr   *audioStderr
	bytes    []byte
	samples  []float64
	frames   int64
	done     bool
}

func startAudioDecoder(ctx context.Context, ffmpeg, path string, index int) (*audioDecoder, error) {
	return startAudioDecoderWithTiming(ctx, ffmpeg, path, index, false)
}

func startTimelineAudioDecoder(ctx context.Context, ffmpeg, path string, index int) (*audioDecoder, error) {
	return startAudioDecoderWithTiming(ctx, ffmpeg, path, index, true)
}

func startAudioDecoderWithTiming(ctx context.Context, ffmpeg, path string, index int, timeline bool) (*audioDecoder, error) {
	args := []string{"-nostdin", "-v", "error", "-xerror", "-err_detect", "explode", "-threads", "1"}
	if timeline {
		args = append(args, "-copyts", "-start_at_zero")
	}
	args = append(args, "-i", path, "-map", fmt.Sprintf("0:%d", index), "-vn", "-sn", "-dn", "-af", "aresample=48000:async=1:first_pts=0", "-ac", "2", "-ar", "48000", "-threads", "1", "-f", "f32le", "pipe:1")
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	stderr := &audioStderr{}
	cmd.Stderr = stderr
	// Own the read end so Wait can observe the process exit without closing
	// unread PCM. Arm a deadline only while the consumer is reading.
	pipe, writeEnd, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if err = pipe.SetReadDeadline(time.Time{}); err != nil {
		pipe.Close()
		writeEnd.Close()
		return nil, fmt.Errorf("prepare audio pipe deadline: %w", err)
	}
	cmd.Stdout = writeEnd
	defer writeEnd.Close()
	group, err := process.Prepare(cmd)
	if err != nil {
		pipe.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		pipe.Close()
		group.Close()
		return nil, fmt.Errorf("start audio decoder: %w", err)
	}
	stopRead := context.AfterFunc(ctx, func() { _ = pipe.Close() })
	decoder := &audioDecoder{
		cmd: cmd, group: group, pipe: pipe, stopRead: stopRead, waitDone: make(chan struct{}), stderr: stderr,
		bytes: make([]byte, audioWindowFrames*8), samples: make([]float64, audioWindowFrames*2),
	}
	go decoder.wait()
	return decoder, nil
}

func (d *audioDecoder) wait() {
	err := d.cmd.Wait()
	d.readMu.Lock()
	defer d.readMu.Unlock()
	d.waitErr = err
	close(d.waitDone)
	if d.reading {
		_ = d.pipe.SetReadDeadline(time.Now().Add(d.cmd.WaitDelay))
	}
}

func (d *audioDecoder) readPCM(bytes []byte) (int, error) {
	d.readMu.Lock()
	d.reading = true
	select {
	case <-d.waitDone:
		_ = d.pipe.SetReadDeadline(time.Now().Add(d.cmd.WaitDelay))
	default:
	}
	d.readMu.Unlock()
	n, err := io.ReadFull(d.pipe, bytes)
	d.readMu.Lock()
	d.reading = false
	d.readMu.Unlock()
	return n, err
}

func (d *audioDecoder) readBlock() ([]float64, error) {
	return d.readFrames(audioWindowFrames)
}

// A limit of zero reads until EOF. This checks discarded samples on the same
// normalised clock as the retained comparison, independent of edge detection.
func (d *audioDecoder) discardSilenceUntil(limit int64) error {
	for !d.done && (limit == 0 || d.frames < limit) {
		block := int64(audioWindowFrames)
		if limit != 0 {
			block = min(block, limit-d.frames)
		}
		samples, err := d.readFrames(block)
		if err != nil {
			return err
		}
		for i, sample := range samples {
			if sample != 0 {
				frame := d.frames - int64(len(samples)/2) + int64(i/2)
				return fmt.Errorf("discarded audio is not silent at %.3fs", float64(frame)/audioRate)
			}
		}
	}
	return nil
}

func (d *audioDecoder) readRetainedBlock(end int64) ([]float64, error) {
	if end == 0 {
		return d.readBlock()
	}
	return d.readFrames(min(audioWindowFrames, end-d.frames))
}

func (d *audioDecoder) readFrames(frames int64) ([]float64, error) {
	if d.done || frames <= 0 {
		return nil, nil
	}
	n, err := d.readPCM(d.bytes[:frames*8])
	if errors.Is(err, os.ErrDeadlineExceeded) {
		<-d.waitDone
		waitErr := d.waitErr
		if waitErr == nil {
			waitErr = exec.ErrWaitDelay
		}
		return nil, fmt.Errorf("decode output did not close: %w: %s", waitErr, strings.TrimSpace(string(d.stderr.data)))
	}
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	if err != nil {
		<-d.waitDone
		if d.waitErr != nil {
			return nil, fmt.Errorf("decode: %w: %s", d.waitErr, strings.TrimSpace(string(d.stderr.data)))
		}
		d.done = true
	}
	if n%8 != 0 {
		return nil, fmt.Errorf("partial stereo PCM frame")
	}
	d.frames += int64(n / 8)
	out := d.samples[:n/4]
	for i := range out {
		x := float64(math.Float32frombits(binary.LittleEndian.Uint32(d.bytes[i*4:])))
		if !finiteAudio(x) {
			return nil, fmt.Errorf("non-finite decoded PCM")
		}
		out[i] = x
	}
	return out, nil
}

// Matching decoders can both stop early with exit status 0. Check their declared
// stream ends independently, after normalising a ranged decode's container clock.
func (d *audioDecoder) validateEOF(name string, stream Stream, formatStart float64, strict bool) error {
	if strict && len(d.stderr.data) != 0 {
		return fmt.Errorf("%s audio stream %d reported a decode error: %s", name, stream.Index, strings.TrimSpace(string(d.stderr.data)))
	}
	if end, known := stream.EndSeconds(); known {
		expected := math.Max(0, end-formatStart)
		decoded := float64(d.frames) / audioRate
		if math.Abs(decoded-expected) > float64(audioDurationToleranceFrames)/audioRate+1.0/audioRate {
			return fmt.Errorf("%s audio stream %d decoded end %.3fs differs from declared end %.3fs (150ms tolerance)", name, stream.Index, decoded, expected)
		}
	}
	return nil
}

func (d *audioDecoder) close() {
	d.stopRead()
	d.pipe.Close()
	_ = d.group.Kill()
	<-d.waitDone
	d.group.Close()
}
func FileSHA256(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return ReaderSHA256(ctx, f)
}

func ReaderSHA256(ctx context.Context, r io.Reader) (string, error) {
	h := sha256.New()
	buf := make([]byte, 128*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := r.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
