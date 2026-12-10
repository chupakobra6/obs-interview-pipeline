package media

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/process"
)

// Scale and transfer only the first frame in each second and abrupt-cut
// candidates. Keep the decoded PTS without generating frames to fill gaps.
func decodeVisualFrames(ctx context.Context, ffmpeg, input string, stream int, visit func(time.Duration, *image.YCbCr) error) (time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	streamSpec := strconv.Itoa(stream)
	const firstOrNextSecond = "eq(n,0)+gt(floor(t+0.000001),floor(prev_selected_t+0.000001))"
	// scene is a cheap preselection on adjacent decoded frames. Register 0
	// stores the previous scene candidate's time plus 1 (0 means not set).
	// The grid must not suppress a quick cut just after one of its samples.
	const abruptCut = "if(gt(scene,0.20)*if(ld(0),gte(t+1-ld(0),0.25),1),st(0,t+1),0)"
	filter := "[0:" + streamSpec + "]select='" + firstOrNextSecond + "+" + abruptCut + "'," +
		visualScale() + ",format=yuv420p,showinfo=checksum=0[stills]"
	// The first output consumes every decoded video frame at its native PTS.
	// Its final progress time proves the decode didn't stop at a still.
	command := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "level+info", "-nostdin", "-nostats", "-xerror",
		"-err_detect", "explode", "-threads", "4", "-i", input, "-filter_complex_threads", "2", "-filter_complex", filter,
		"-map", "0:"+streamSpec, "-fps_mode", "passthrough", "-c:v", "wrapped_avframe", "-f", "null", "/dev/null",
		"-map", "[stills]", "-fps_mode", "passthrough", "-f", "yuv4mpegpipe", "pipe:1",
		"-stats_period", "60", "-progress", "pipe:2")
	group, err := process.Prepare(command)
	if err != nil {
		return 0, err
	}
	defer group.Close()
	stdout, err := command.StdoutPipe()
	if err != nil {
		return 0, err
	}
	defer stdout.Close()
	stderr, err := command.StderrPipe()
	if err != nil {
		return 0, err
	}
	defer stderr.Close()
	if err := command.Start(); err != nil {
		return 0, fmt.Errorf("start visual decoder: %w", err)
	}
	stamps := make(chan time.Duration, 64)
	report := make(chan visualDecodeReport, 1)
	go func() {
		defer close(stamps)
		report <- readVisualStamps(ctx, stderr, stamps)
	}()

	last, readErr := readVisualFrames(stdout, stamps, visit)
	if readErr != nil {
		_ = group.Kill()
		cancel()
	}
	// Drain stderr before Wait closes both pipes. Any remaining PTS has no
	// matching picture and is a failure, even if the child exits successfully.
	for range stamps {
		if readErr == nil {
			readErr = fmt.Errorf("visual decoder reported a timestamp without a picture")
		}
	}
	decoded := <-report
	waitErr := command.Wait()
	_ = group.Kill()
	if err := errors.Join(readErr, decoded.err, waitErr); err != nil {
		return 0, fmt.Errorf("decode visual context: %w", err)
	}
	if !decoded.completed || decoded.end <= 0 || decoded.end < last {
		return 0, fmt.Errorf("visual decoder did not report completed playback")
	}
	return decoded.end, nil
}

type visualDecodeReport struct {
	end       time.Duration
	completed bool
	err       error
}

func readVisualStamps(ctx context.Context, diagnostics io.Reader, stamps chan<- time.Duration) visualDecodeReport {
	scanner := bufio.NewScanner(diagnostics)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	var report visualDecodeReport
	var decoderError, invalidTimestamp string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "[error]") || strings.Contains(line, "[fatal]") || strings.Contains(line, "File ended prematurely") {
			if decoderError == "" {
				decoderError = line
			}
		}
		if !strings.HasPrefix(line, "[Parsed_showinfo_") {
			key, value, _ := strings.Cut(line, "=")
			switch key {
			case "out_time_us":
				micros, err := strconv.ParseInt(value, 10, 64)
				report.end, _ = edgeDuration(float64(micros) / 1e6)
				if err != nil {
					report.end = 0
				}
			case "progress":
				report.completed = value == "end"
			}
			continue
		}
		_, value, ok := strings.Cut(line, " pts_time:")
		if !ok {
			continue
		}
		value, _, _ = strings.Cut(strings.TrimSpace(value), " ")
		stamp, ok := edgeSeconds(value)
		if !ok || stamp < 0 {
			invalidTimestamp = value
			stamp = -1
		}
		select {
		case stamps <- stamp:
		case <-ctx.Done():
			report.err = ctx.Err()
			return report
		}
	}
	if decoderError != "" {
		report.err = fmt.Errorf("%s", decoderError)
	} else if invalidTimestamp != "" {
		report.err = fmt.Errorf("invalid visual timestamp %q", invalidTimestamp)
	} else {
		report.err = scanner.Err()
	}
	return report
}

func readVisualFrames(frames io.Reader, stamps <-chan time.Duration, visit func(time.Duration, *image.YCbCr) error) (time.Duration, error) {
	reader := bufio.NewReader(frames)
	picture, err := visualPicture(reader)
	if err != nil {
		return 0, err
	}
	last := time.Duration(-1)
	for {
		header, err := reader.ReadSlice('\n')
		if err == io.EOF && len(header) == 0 && last >= 0 {
			return last, nil
		}
		if err != nil || string(header) != "FRAME\n" {
			return 0, fmt.Errorf("missing or malformed visual frame boundary")
		}
		if _, err := io.ReadFull(reader, picture.Y); err != nil {
			return 0, fmt.Errorf("read visual luminance: %w", err)
		}
		if _, err := io.ReadFull(reader, picture.Cb); err != nil {
			return 0, fmt.Errorf("read visual blue chrominance: %w", err)
		}
		if _, err := io.ReadFull(reader, picture.Cr); err != nil {
			return 0, fmt.Errorf("read visual red chrominance: %w", err)
		}
		stamp, ok := <-stamps
		if !ok || stamp <= last {
			return 0, fmt.Errorf("decoded visual frame has no increasing timestamp")
		}
		if err := visit(stamp, picture); err != nil {
			return 0, err
		}
		last = stamp
	}
}

func visualPicture(reader *bufio.Reader) (*image.YCbCr, error) {
	header, err := reader.ReadSlice('\n')
	if err != nil || !strings.HasPrefix(string(header), "YUV4MPEG2 ") {
		return nil, fmt.Errorf("visual decoder did not produce a YUV4MPEG2 header")
	}
	var width, height int
	var chroma string
	for _, field := range strings.Fields(string(header)) {
		switch field[0] {
		case 'W':
			width, _ = strconv.Atoi(field[1:])
		case 'H':
			height, _ = strconv.Atoi(field[1:])
		case 'C':
			chroma = field[1:]
		}
	}
	if width <= 0 || width > visualMaxSide || height <= 0 || height > visualMaxSide ||
		width%2 != 0 || height%2 != 0 || chroma != "420jpeg" {
		return nil, fmt.Errorf("invalid visual stream geometry %dx%d (chroma %q)", width, height, chroma)
	}
	return image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420), nil
}
