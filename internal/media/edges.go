package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/process"
)

const (
	// Even a proven empty edge keeps visual/audio context around its boundary.
	edgeContext = time.Second
	// MKV can round adjacent video timestamps and audio packet timestamps to ms.
	edgeClockTolerance = 2 * time.Millisecond
	// The MP4 container may count the last sample differently from the AAC decoder.
	edgeAudioPadding   = 50 * time.Millisecond
	maxEdgeVideoFrames = 2_000_000
)

// EdgeRange describes one continuous retained interval on the original timeline,
// normalised to the container start. End and EndFrame are exclusive. The zero
// value means the whole input, on the ordinary untrimmed path.
type EdgeRange struct {
	Start          time.Duration `json:"start_ns"`
	End            time.Duration `json:"end_ns"`
	SourceDuration time.Duration `json:"source_duration_ns"`
	VideoStart     time.Duration `json:"video_start_ns"`
	VideoEnd       time.Duration `json:"video_end_ns"`
	StartFrame     int64         `json:"start_frame"`
	EndFrame       int64         `json:"end_frame"`
	FrameStep      int64         `json:"frame_step"`
	SourceSHA256   string        `json:"source_sha256"`
}

func (r EdgeRange) Trimmed() bool { return r != (EdgeRange{}) }

func (r EdgeRange) Duration() time.Duration { return r.End - r.Start }

func (r EdgeRange) Validate() error {
	if !r.Trimmed() {
		return nil
	}
	digest, err := hex.DecodeString(r.SourceSHA256)
	if err != nil || len(digest) != sha256.Size || strings.ToLower(r.SourceSHA256) != r.SourceSHA256 ||
		r.Start < 0 || r.End <= r.Start || r.End > r.SourceDuration || (r.Start == 0 && r.End == r.SourceDuration) ||
		r.VideoStart != 0 || r.VideoEnd <= r.Start || (r.End < r.SourceDuration && r.End >= r.VideoEnd) ||
		r.VideoEnd < r.SourceDuration-edgeAudioPadding || r.VideoEnd-r.SourceDuration > edgeClockTolerance ||
		r.StartFrame < 0 || r.EndFrame <= r.StartFrame || (r.Start == 0) != (r.StartFrame == 0) ||
		r.FrameStep < 1 || r.StartFrame%r.FrameStep != 0 || (r.End < r.SourceDuration && r.EndFrame%r.FrameStep != 0) {
		return fmt.Errorf("invalid retained media range")
	}
	return nil
}

// DetectSafeEdgeRange proves coincident digital silence and identical native
// video frames on each edge. Speech detection, quiet sound, absent packets and
// missing timestamps cannot prove that anything is removable.
func DetectSafeEdgeRange(ctx context.Context, ffmpeg, input string, source Probe, targetFPS int) (EdgeRange, error) {
	if err := ctx.Err(); err != nil {
		return EdgeRange{}, err
	}
	audios, video := source.Audios(), Stream{}
	videoCount := 0
	for _, stream := range source.Streams {
		if stream.CodecType == "video" {
			video, videoCount = stream, videoCount+1
		}
	}
	duration, durationKnown := edgeSeconds(source.Format.Duration)
	_, originKnown := edgeSeconds(source.Format.StartTime)
	if !durationKnown || duration <= 2*edgeContext || !originKnown || videoCount != 1 ||
		len(source.Chapters) != 0 || len(audios) == 0 || len(audios) > MaxAudioTracks || len(source.Streams) != 1+len(audios) {
		return EdgeRange{}, nil
	}
	cadence, ok := edgeVideoCadence(video, targetFPS)
	if !ok {
		return EdgeRange{}, nil
	}
	identity, err := InspectFileIdentity(input)
	if err != nil {
		return EdgeRange{}, err
	}
	audio, ok := measureAudioEdges(ctx, ffmpeg, input, audios, duration)
	if !ok || !audio.canTrim(duration) {
		return EdgeRange{}, ctx.Err()
	}
	// Most inputs have no candidate. Only bind the source bytes and repeat
	// audio for inputs where a cut is possible, before the video proof.
	digest, err := FileSHA256(ctx, input)
	if err != nil {
		return EdgeRange{}, err
	}
	audio, ok = measureAudioEdges(ctx, ffmpeg, input, audios, duration)
	if !ok || !audio.canTrim(duration) {
		return EdgeRange{}, ctx.Err()
	}
	pictures, ok := measureVideoEdges(ctx, ffmpeg, input, video.Index, duration, audio, cadence)
	if !ok || (!pictures.changed && !audio.changed) {
		return EdgeRange{}, ctx.Err()
	}

	startLimit := min(audio.prefix, pictures.prefix) - edgeContext
	endLimit := max(audio.suffix, pictures.suffix) + edgeContext
	frames := pictures.starts
	startFrame := max(0, sort.Search(len(frames), func(i int) bool { return frames[i] > startLimit })-1)
	endFrame := len(frames)
	if endLimit < duration {
		endFrame = sort.Search(len(frames), func(i int) bool { return frames[i] >= endLimit })
	}
	var startTime time.Duration
	endTime := duration
	if cadence.step > 1 {
		// Encode at the existing output phase before dropping frames. Round
		// outward on both the decoded and normalized frame grids.
		startFrame -= startFrame % cadence.step
		if startFrame > 0 && cadence.at(startFrame) > startLimit {
			startFrame -= cadence.step
		}
		startTime = cadence.at(startFrame)
		endFrame += (cadence.step - endFrame%cadence.step) % cadence.step
		if endFrame < len(frames) && cadence.at(endFrame) < endLimit {
			endFrame += cadence.step
		}
		if endFrame < len(frames) && cadence.at(endFrame) < duration {
			endTime = cadence.at(endFrame)
		} else {
			endFrame = len(frames)
		}
	} else {
		startTime = frames[startFrame]
		if endFrame < len(frames) {
			endTime = frames[endFrame]
		}
	}
	edge := EdgeRange{
		Start: startTime, End: endTime, SourceDuration: duration,
		VideoStart: frames[0], VideoEnd: pictures.end, StartFrame: int64(startFrame), EndFrame: int64(endFrame), FrameStep: int64(cadence.step),
		SourceSHA256: digest,
	}
	if (edge.Start == 0 && edge.End == duration) || edge.End <= edge.Start {
		return EdgeRange{}, nil
	}

	finalDigest, err := FileSHA256(ctx, input)
	if err != nil {
		return EdgeRange{}, err
	}
	current, err := InspectFileIdentity(input)
	if err != nil {
		return EdgeRange{}, err
	}
	if current != identity || finalDigest != digest {
		return EdgeRange{}, fmt.Errorf("source changed while proving empty media edges")
	}
	return edge, edge.Validate()
}

type edgeEvents struct {
	prefix  time.Duration
	suffix  time.Duration
	changed bool
}

func (e edgeEvents) canTrim(duration time.Duration) bool {
	return e.prefix > edgeContext || e.suffix < duration-edgeContext
}

type edgeAudioTrack struct {
	start  time.Duration
	end    time.Duration
	seen   bool
	events edgeEvents
}

func measureAudioEdges(ctx context.Context, ffmpeg, input string, audios []Stream, duration time.Duration) (edgeEvents, bool) {
	tracks, ok := measureAudioTracks(ctx, ffmpeg, input, audios)
	common := edgeEvents{prefix: duration}
	for _, track := range tracks {
		if !track.seen || track.end > duration+edgeAudioPadding {
			return edgeEvents{}, false
		}
		// With a late track start, leave the head alone; with an early EOF,
		// leave the tail alone. The opposite cut must keep part of every track.
		common.prefix = min(common.prefix, track.end)
		common.suffix = max(common.suffix, track.start)
		if track.start != 0 {
			common.prefix = 0
		}
		if track.end < duration-edgeClockTolerance {
			common.suffix = duration
		}
		if track.events.changed {
			common.prefix = min(common.prefix, track.events.prefix)
			common.suffix = max(common.suffix, track.events.suffix)
			common.changed = true
		}
	}
	return common, ok
}

// VerifyDigitalSilence checks every source channel before mixing or
// resampling. A quiet or cancelled signal is not digital silence.
func VerifyDigitalSilence(ctx context.Context, ffmpeg, input string, source Probe, proof AudioVerification) error {
	audios := source.Audios()
	if err := proof.ValidateSilentTranscriptionMix(len(audios)); err != nil {
		return err
	}
	// A single demuxer reading several tracks can end early on OBS files.
	// Decode each track independently and require the end time to agree
	// with its separately verified PCM length (allowing resampling rounding).
	for i, stream := range audios {
		tracks, ok := measureAudioTracks(ctx, ffmpeg, input, []Stream{stream})
		if !ok || !tracks[0].seen || absAudioFrames(audioFrameAt(tracks[0].end)-proof.SourceSamples[i]) > 2 {
			return fmt.Errorf("could not confirm complete native-channel decode of audio track %d; source kept", stream.Index)
		}
		if tracks[0].events.changed {
			return fmt.Errorf("audio track %d had nonzero samples; source kept", stream.Index)
		}
	}
	return ctx.Err()
}

func measureAudioTracks(ctx context.Context, ffmpeg, input string, audios []Stream) ([]edgeAudioTrack, bool) {
	// No mixing or resampling. Every native channel must decode to zero bytes;
	// unusual encodings of silence (e.g. negative floating-point zero) stay.
	tracks := make([]edgeAudioTrack, len(audios))
	outputs := make([]string, 0, len(audios)*2+2)
	for _, audio := range audios {
		outputs = append(outputs, "-map", fmt.Sprintf("0:%d", audio.Index))
	}
	outputs = append(outputs, "-c:a", "pcm_f64le")
	zeroHashes := map[int]string{}
	ok := readEdgeFrames(ctx, ffmpeg, input, outputs, len(tracks), func(frame edgeFrame) bool {
		track, channels := &tracks[frame.stream], audios[frame.stream].Channels
		if channels <= 0 || channels > 64 || frame.timeBase.n != 1 || frame.size%(8*channels) != 0 ||
			int64(frame.size/(8*channels)) != frame.ticks || (track.seen && !edgeAdjacent(frame, track.end)) {
			return false
		}
		if !track.seen {
			track.start = frame.start
		}
		track.seen, track.end = true, frame.end
		zero, found := zeroHashes[frame.size]
		if !found {
			if frame.size > 16*1024*1024 {
				return false
			}
			sum := sha256.Sum256(make([]byte, frame.size))
			zero = hex.EncodeToString(sum[:])
			if len(zeroHashes) < 64 {
				zeroHashes[frame.size] = zero
			}
		}
		if frame.hash != zero {
			if !track.events.changed {
				track.events.prefix = frame.start
			}
			track.events.suffix = frame.end
			track.events.changed = true
		}
		return true
	})
	return tracks, ok
}

type edgeVideo struct {
	edgeEvents
	starts []time.Duration
	end    time.Duration
}

type edgeCadence struct {
	fps  float64
	step int
}

func edgeVideoCadence(video Stream, targetFPS int) (edgeCadence, bool) {
	fps := FrameRate(video.AvgFrameRate)
	if !positiveFinite(fps) || targetFPS <= 0 {
		return edgeCadence{}, false
	}
	if MatchesFrameRate(video, targetFPS) {
		return edgeCadence{fps: fps, step: 1}, true
	}
	ratio := fps / float64(targetFPS)
	step := math.Round(ratio)
	if step < 2 || step > maxEdgeVideoFrames || fps != float64(targetFPS)*step {
		return edgeCadence{}, false
	}
	return edgeCadence{fps: float64(targetFPS) * step, step: int(step)}, true
}

func (c edgeCadence) at(frame int) time.Duration {
	return time.Duration(math.Round(float64(frame) * float64(time.Second) / c.fps))
}

func measureVideoEdges(ctx context.Context, ffmpeg, input string, index int, duration time.Duration, audio edgeEvents, cadence edgeCadence) (edgeVideo, bool) {
	head, tail := audio.prefix, audio.suffix
	if head <= edgeContext {
		head = -time.Second
	}
	if tail >= duration-edgeContext {
		tail = duration + edgeAudioPadding
	}
	// Decode once for exact frame indices and EOF. The clock output wraps
	// AVFrames without copying the picture. Hash all native pixel planes, but
	// only at the two edges where audio allows a cut.
	graph := fmt.Sprintf("[0:%d]split[clock][candidate];[candidate]select='lte(t,%.9f)+gte(t,%.9f)'[edge]",
		index, (head + edgeClockTolerance).Seconds(), (tail - edgeClockTolerance).Seconds())
	args := []string{"-filter_complex", graph, "-map", "[clock]", "-map", "[edge]",
		"-c:v:0", "wrapped_avframe", "-c:v:1", "rawvideo", "-pix_fmt:v:1", "+",
		"-enc_time_base:v", "filter", "-fps_mode:v", "passthrough"}
	pictures := edgeVideo{edgeEvents: edgeEvents{prefix: duration}}
	hashes := map[time.Duration]string{}
	var size int
	ok := readEdgeFrames(ctx, ffmpeg, input, args, 2, func(frame edgeFrame) bool {
		if frame.stream == 1 {
			if (size != 0 && frame.size != size) || len(hashes) >= maxEdgeVideoFrames || hashes[frame.start] != "" {
				return false
			}
			hashes[frame.start], size = frame.hash, frame.size
			return true
		}
		seen := len(pictures.starts) != 0
		drift := frame.start - cadence.at(len(pictures.starts))
		if len(pictures.starts) >= maxEdgeVideoFrames ||
			(!seen && frame.start != 0) ||
			drift < -edgeClockTolerance || drift > edgeClockTolerance ||
			(seen && (!edgeAdjacent(frame, pictures.end) || frame.start <= pictures.starts[len(pictures.starts)-1])) {
			return false
		}
		pictures.starts = append(pictures.starts, frame.start)
		pictures.end = frame.end
		return true
	})
	drift := pictures.end - cadence.at(len(pictures.starts))
	if !ok || len(pictures.starts) < 2 || pictures.end < duration-edgeAudioPadding || pictures.end > duration+edgeClockTolerance ||
		drift < -edgeClockTolerance || drift > edgeClockTolerance {
		return edgeVideo{}, false
	}
	var previousHash string
	for i, start := range pictures.starts {
		if start > head && start < tail {
			previousHash = ""
			continue
		}
		hash := hashes[start]
		if hash == "" {
			return edgeVideo{}, false
		}
		if previousHash != "" && hash != previousHash {
			pictures.prefix = min(pictures.prefix, start)
			pictures.suffix, pictures.changed = start, true
		} else if previousHash == "" && i > 0 {
			// The first checked tail frame may differ from the unchecked frame
			// immediately before it. Keep the same margin from this boundary.
			pictures.suffix = start
		}
		previousHash = hash
	}
	if pictures.end < duration-edgeClockTolerance {
		pictures.suffix = duration
	}
	return pictures, true
}

func edgeAdjacent(frame edgeFrame, previousEnd time.Duration) bool {
	return frame.start >= previousEnd-edgeClockTolerance && frame.start <= previousEnd+edgeClockTolerance && frame.end > previousEnd
}

type edgeFrame struct {
	stream   int
	timeBase edgeTimeBase
	ticks    int64
	start    time.Duration
	end      time.Duration
	size     int
	hash     string
}

type edgeTimeBase struct {
	n, d int64
}

func (tb edgeTimeBase) duration(ticks int64) (time.Duration, bool) {
	return edgeDuration(float64(ticks) / float64(tb.d) * float64(tb.n))
}

func edgeSeconds(raw string) (time.Duration, bool) {
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	return edgeDuration(seconds)
}

func edgeDuration(seconds float64) (time.Duration, bool) {
	nanos := math.Round(seconds * float64(time.Second))
	if math.IsNaN(nanos) || nanos <= math.MinInt64 || nanos >= math.MaxInt64 {
		return 0, false
	}
	return time.Duration(nanos), true
}

func readEdgeFrames(ctx context.Context, ffmpeg, input string, outputs []string, streams int, consume func(edgeFrame) bool) bool {
	// Copy timestamps across stream mapping, then shift the shared container
	// origin to zero. A filter-specific STARTPTS would hide offset tracks.
	args := []string{"-nostdin", "-v", "warning", "-xerror", "-err_detect", "explode",
		"-guess_layout_max", "0", "-copyts", "-start_at_zero", "-i", input}
	args = append(args, outputs...)
	args = append(args, "-f", "framehash", "pipe:1")
	report := &edgeFrameReport{timeBases: make([]edgeTimeBase, streams), consume: consume}
	var diagnostics audioStderr
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	cmd.Stdout, cmd.Stderr = report, &diagnostics
	group, err := process.Prepare(cmd)
	if err != nil {
		return false
	}
	defer group.Close()
	err = cmd.Run()
	if cmd.Process != nil {
		_ = group.Kill()
	}
	return err == nil && len(diagnostics.data) == 0 && report.hashOK && !report.invalid && len(report.partial) == 0
}

type edgeFrameReport struct {
	timeBases []edgeTimeBase
	consume   func(edgeFrame) bool
	partial   string
	hashOK    bool
	invalid   bool
}

// ffmpeg writes bounded records; retain only the last partial line.
func (r *edgeFrameReport) Write(p []byte) (int, error) {
	if r.invalid {
		return len(p), nil
	}
	left := r.partial + string(p)
	for {
		line, rest, complete := strings.Cut(left, "\n")
		if !complete {
			r.partial = left
			r.invalid = len(left) > 4096
			return len(p), nil
		}
		if !r.line(line) {
			r.invalid = true
			return len(p), nil
		}
		left = rest
	}
}

func (r *edgeFrameReport) line(line string) bool {
	if line == "#hash: SHA256" {
		r.hashOK = true
	}
	if clock, ok := strings.CutPrefix(line, "#tb "); ok {
		stream, ratio, found := strings.Cut(clock, ": ")
		index, err := strconv.Atoi(stream)
		if !found || err != nil || index < 0 || index >= len(r.timeBases) || r.timeBases[index].d != 0 {
			return false
		}
		num, den, found := strings.Cut(ratio, "/")
		n, nErr := strconv.ParseInt(num, 10, 64)
		d, dErr := strconv.ParseInt(den, 10, 64)
		if !found || nErr != nil || dErr != nil || n <= 0 || d <= 0 {
			return false
		}
		r.timeBases[index] = edgeTimeBase{n: n, d: d}
		return true
	}
	if strings.HasPrefix(line, "#") {
		return true
	}
	fields := strings.Split(line, ",")
	if !r.hashOK || len(fields) != 6 {
		return false
	}
	var values [5]int64
	for i, field := range fields[:5] {
		value, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
		if err != nil {
			return false
		}
		values[i] = value
	}
	stream, pts, ticks, size := values[0], values[2], values[3], values[4]
	hash := strings.TrimSpace(fields[5])
	if stream < 0 || stream >= int64(len(r.timeBases)) || pts < 0 || pts != values[1] ||
		ticks <= 0 || ticks > math.MaxInt64-pts || size <= 0 || size > math.MaxInt || len(hash) != 2*sha256.Size {
		return false
	}
	tb := r.timeBases[stream]
	start, startOK := tb.duration(pts)
	end, endOK := tb.duration(pts + ticks)
	return startOK && endOK && end > start && r.consume(edgeFrame{
		stream: int(stream), timeBase: tb, ticks: ticks, start: start, end: end, size: int(size), hash: hash,
	})
}
