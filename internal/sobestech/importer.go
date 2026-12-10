package sobestech

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/media"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
	jobqueue "github.com/chupakobra6/obs-interview-pipeline/internal/queue"
)

const (
	receiptVersion               = 1
	maximumImportAttempts        = 3
	dependencyRetryDelay         = 15 * time.Minute
	audioProofManifestVersion    = 4
	edgeProofManifestVersion     = 5
	dependencyValidationRevision = "3"
)

var recordingTimestampPattern = regexp.MustCompile(`_([0-9]{4}-[0-9]{2}-[0-9]{2})_([0-9]{2}-[0-9]{2}-[0-9]{2})\.[0-9]+$`)

type ProbeFunc func(context.Context, string, string) (media.Probe, error)
type PromptFunc func(stagingPath, receiptID string) error

type Importer struct {
	Config config.Config
	Probe  ProbeFunc
	Prompt PromptFunc
	Now    func() time.Time
}

type Report struct {
	Scanned  int    `json:"scanned"`
	Prompted int    `json:"prompted"`
	Skipped  int    `json:"skipped"`
	Errors   int    `json:"errors"`
	Items    []Item `json:"items,omitempty"`
}

type Item struct {
	SourcePath  string `json:"source_path"`
	StagingPath string `json:"staging_path,omitempty"`
	JobID       string `json:"job_id,omitempty"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
}

type sourceManifest struct {
	ID           string          `json:"id"`
	Title        string          `json:"title"`
	Status       string          `json:"status"`
	Path         string          `json:"path"`
	ManifestPath string          `json:"manifestPath"`
	SizeBytes    int64           `json:"sizeBytes"`
	DurationMS   int64           `json:"durationMs"`
	Error        json.RawMessage `json:"error"`
}

type receipt struct {
	Version              int                 `json:"version"`
	SourceID             string              `json:"source_id"`
	SourcePath           string              `json:"source_path"`
	ManifestPath         string              `json:"manifest_path"`
	SourceSizeBytes      int64               `json:"source_size_bytes"`
	SourceModifiedAtNano int64               `json:"source_modified_at_unix_nano"`
	StagingPath          string              `json:"staging_path"`
	SourceSHA256         string              `json:"source_sha256,omitempty"`
	ManifestSHA256       string              `json:"manifest_sha256,omitempty"`
	SourceIdentity       *media.FileIdentity `json:"source_identity,omitempty"`
	StagingIdentity      *media.FileIdentity `json:"staging_identity,omitempty"`
	JobID                string              `json:"job_id,omitempty"`
	Status               string              `json:"status"`
	UpdatedAt            time.Time           `json:"updated_at"`
	Error                string              `json:"error,omitempty"`
	Attempts             int                 `json:"attempts,omitempty"`
	NextAttemptAt        time.Time           `json:"next_attempt_at,omitempty"`
	DependencyKey        string              `json:"dependency_key,omitempty"`
	RetryCondition       string              `json:"retry_condition,omitempty"`
}

// An unavailable tool can recover without changing the recording files.
type retryOnTimerError struct{ error }

type finalManifest struct {
	Version             int                     `json:"version"`
	SourcePath          string                  `json:"source_path"`
	SourceProbe         media.Probe             `json:"source_probe"`
	OutputProbe         media.Probe             `json:"output_probe"`
	Options             policy.Options          `json:"options"`
	AudioVerification   media.AudioVerification `json:"audio_verification"`
	VideoPlaybackSHA256 string                  `json:"video_playback_sha256,omitempty"`
	Compression         struct {
		AudioMode         string           `json:"audio_mode"`
		SourceAudioTracks int              `json:"source_audio_tracks"`
		OutputAudioTracks int              `json:"output_audio_tracks"`
		AudioBitrateKbps  int              `json:"audio_bitrate_kbps"`
		EdgeTrim          *media.EdgeRange `json:"edge_trim,omitempty"`
	} `json:"compression"`
}

func New(cfg config.Config) Importer {
	return Importer{
		Config: cfg,
		Probe:  media.Inspect,
		Now:    time.Now,
	}
}

func (i Importer) Import(ctx context.Context) (Report, error) {
	var report Report
	if _, err := os.Stat(i.Config.SobesTechInputDir); errors.Is(err, os.ErrNotExist) {
		return report, nil
	} else if err != nil {
		return report, fmt.Errorf("inspect SobesTech recordings root: %w", err)
	}
	if err := os.MkdirAll(i.Config.SobesTechReceiptsDir(), 0o700); err != nil {
		return report, fmt.Errorf("create SobesTech receipt directory: %w", err)
	}
	lock, acquired, err := acquireLock(filepath.Join(i.Config.StateDir, "sobestech-importer.lock"))
	if err != nil {
		return report, err
	}
	if !acquired {
		return report, nil
	}
	defer func() {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		_ = lock.Close()
	}()

	manifestPaths, err := discoverManifests(i.Config.SobesTechInputDir)
	if err != nil {
		return report, err
	}
	var itemErrors []error
	for _, manifestPath := range manifestPaths {
		if err := ctx.Err(); err != nil {
			return report, errors.Join(err, errors.Join(itemErrors...))
		}
		report.Scanned++
		retryPath, retryPathErr := i.retryReceiptPath(manifestPath)
		if retryPathErr != nil {
			report.Errors++
			itemErrors = append(itemErrors, retryPathErr)
			continue
		}
		saved, hasRetry := readReceipt(retryPath)
		if hasRetry && saved.DependencyKey == i.retryDependencies(manifestPath) {
			if saved.Status == "failed" || (!saved.NextAttemptAt.IsZero() && i.Now().Before(saved.NextAttemptAt)) {
				report.Skipped++
				continue
			}
		} else {
			saved = receipt{}
		}
		item, action, itemErr := i.importManifest(ctx, manifestPath)
		if itemErr != nil {
			if ctx.Err() != nil {
				return report, errors.Join(ctx.Err(), errors.Join(itemErrors...))
			}
			saved.Version = receiptVersion
			saved.ManifestPath = manifestPath
			saved.Attempts = min(saved.Attempts+1, maximumImportAttempts)
			saved.Status = "retrying"
			saved.Error = itemErr.Error()
			saved.UpdatedAt = i.Now()
			saved.DependencyKey = i.retryDependencies(manifestPath)
			saved.RetryCondition = "dependency-change-or-time"
			if saved.Attempts >= maximumImportAttempts {
				var temporary retryOnTimerError
				if errors.As(itemErr, &temporary) {
					saved.NextAttemptAt = i.Now().Add(dependencyRetryDelay)
				} else {
					saved.Status = "failed"
					saved.NextAttemptAt = time.Time{}
					saved.RetryCondition = "dependency-change"
				}
			} else {
				saved.NextAttemptAt = i.Now().Add(time.Duration(1<<(saved.Attempts-1)) * 30 * time.Second)
			}
			if writeErr := writeJSONAtomic(retryPath, saved); writeErr != nil {
				itemErr = errors.Join(itemErr, writeErr)
			}
			report.Errors++
			item.Status = saved.Status
			item.Error = itemErr.Error()
			report.Items = append(report.Items, item)
			itemErrors = append(itemErrors, fmt.Errorf("import %s: %w", manifestPath, itemErr))
			continue
		}
		if hasRetry {
			if err := os.Remove(retryPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				report.Errors++
				itemErrors = append(itemErrors, fmt.Errorf("clear recovered SobesTech retry: %w", err))
			}
		}
		switch action {
		case "prompted":
			report.Prompted++
			report.Items = append(report.Items, item)
		case "tracked", "already-processed":
			report.Items = append(report.Items, item)
		default:
			report.Skipped++
		}
	}
	return report, errors.Join(itemErrors...)
}

func (i Importer) importManifest(ctx context.Context, manifestPath string) (Item, string, error) {
	item := Item{SourcePath: strings.TrimSuffix(manifestPath, filepath.Ext(manifestPath)) + ".mp4"}
	cleanup, hasCleanup := readReceipt(i.cleanupReceiptPath(manifestPath))
	if hasCleanup && cleanup.Status == "cleanup-verified" && cleanup.ManifestPath == manifestPath && cleanup.SourcePath == item.SourcePath {
		if err := i.restoreInterruptedCleanup(cleanup); err != nil {
			return item, "", err
		}
	}
	payload, err := os.ReadFile(manifestPath)
	if err != nil {
		return item, "", fmt.Errorf("read completion manifest: %w", err)
	}
	var manifest sourceManifest
	if err := json.Unmarshal(payload, &manifest); err != nil {
		return item, "", fmt.Errorf("decode completion manifest: %w", err)
	}
	if manifest.Status != "completed" {
		return item, "skipped", nil
	}
	if strings.TrimSpace(manifest.ID) == "" {
		return item, "", fmt.Errorf("completed manifest has no recording id")
	}
	if raw := strings.TrimSpace(string(manifest.Error)); raw != "" && raw != "null" && raw != `""` {
		return item, "", fmt.Errorf("completed manifest contains recording error")
	}
	expectedVideo := strings.TrimSuffix(manifestPath, filepath.Ext(manifestPath)) + ".mp4"
	expectedVideo, err = filepath.Abs(expectedVideo)
	if err != nil {
		return item, "", fmt.Errorf("resolve SobesTech video path: %w", err)
	}
	item.SourcePath = expectedVideo
	if filepath.Clean(manifest.Path) != expectedVideo {
		return item, "", fmt.Errorf("manifest video path %q differs from sibling MP4 %q", manifest.Path, expectedVideo)
	}
	manifestHash := fmt.Sprintf("%x", sha256.Sum256(payload))
	videoInfo, err := os.Lstat(expectedVideo)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && hasCleanup && cleanup.SourcePath == expectedVideo &&
			cleanup.ManifestPath == manifestPath && cleanup.ManifestSHA256 == manifestHash && cleanup.Status == "cleanup-verified" {
			return item, "skipped", nil
		}
		return item, "", fmt.Errorf("inspect completed SobesTech video: %w", err)
	}
	manifestInfo, err := os.Stat(manifestPath)
	if err != nil {
		return item, "", fmt.Errorf("inspect completion manifest: %w", err)
	}
	if !videoInfo.Mode().IsRegular() || videoInfo.Size() <= 0 {
		return item, "", fmt.Errorf("completed SobesTech video is not a non-empty regular file")
	}
	if manifest.SizeBytes > 0 && manifest.SizeBytes != videoInfo.Size() {
		return item, "", fmt.Errorf("manifest size %d differs from video size %d", manifest.SizeBytes, videoInfo.Size())
	}
	latestChange := videoInfo.ModTime()
	if manifestInfo.ModTime().After(latestChange) {
		latestChange = manifestInfo.ModTime()
	}
	if i.Now().Sub(latestChange) < time.Duration(i.Config.SobesTechSettleSeconds)*time.Second {
		return item, "skipped", nil
	}

	stagingPath, err := i.stagingPath(expectedVideo)
	if err != nil {
		return item, "", err
	}
	item.StagingPath = stagingPath
	receiptPath := i.receiptPath(manifest, expectedVideo, videoInfo)
	hadPublishedResult := false
	var validationKey string
	if saved, ok := readReceipt(receiptPath); ok {
		item.JobID = saved.JobID
		item.Status = saved.Status
		if saved.Status == "staged" || saved.Status == "prompted" || saved.Status == "queued" || saved.Status == "done" || saved.Status == "failed" {
			var job jobqueue.Job
			var status string
			var found bool
			if saved.SourceIdentity != nil {
				tagged, lookupErr := jobqueue.Lookup(i.Config, "sobestech-"+receiptID(receiptPath))
				if lookupErr == nil {
					job, status, found = tagged.Job, tagged.Status, true
				} else if !errors.Is(lookupErr, os.ErrNotExist) {
					return item, "", lookupErr
				}
			}
			if !found && saved.Status != "staged" {
				job, status, found = findJob(i.Config, stagingPath)
			}
			if found && (saved.JobID != job.ID || saved.Status != status || saved.Error != job.Error) {
				saved.JobID = job.ID
				saved.Status = status
				saved.Error = job.Error
				saved.UpdatedAt = i.Now()
				if err := writeJSONAtomic(receiptPath, saved); err != nil {
					return item, "", err
				}
				item.JobID = job.ID
				item.Status = status
			}
			if found && status == "done" && job.SobesTech != nil && job.SobesTech.DeleteOriginal &&
				job.SobesTech.ReceiptID == receiptID(receiptPath) && saved.SourceIdentity != nil && saved.StagingIdentity != nil {
				ready, err := i.cleanupReady(job)
				if err != nil {
					return item, "", err
				}
				if !ready {
					return item, "skipped", nil
				}
				if err := i.cleanupOriginal(ctx, saved, job, manifestHash); err != nil {
					return item, "", err
				}
				item.Status = "original-removed"
				return item, "tracked", nil
			}
		}
		switch item.Status {
		case "prompted", "queued", "done", "failed":
			return item, "skipped", nil
		case "already-processed":
			hadPublishedResult = true
			validationKey = i.retryDependencies(manifestPath)
			if saved.DependencyKey == validationKey {
				return item, "skipped", nil
			}
		}
	}
	if validationKey == "" {
		validationKey = i.retryDependencies(manifestPath)
	}
	sourceProbe, err := i.Probe(ctx, i.Config.FFprobeCommand, expectedVideo)
	_, hasVideo := sourceProbe.Video()
	var valid bool
	switch {
	case err != nil:
		err = fmt.Errorf("probe completed SobesTech video: %w", classifyProbeError(err))
	case !hasVideo || sourceProbe.AudioCount() == 0 || sourceProbe.DurationSeconds() <= 0:
		err = fmt.Errorf("completed SobesTech video has invalid media streams")
	default:
		valid, err = i.validExistingFinal(ctx, expectedVideo, stagingPath, sourceProbe)
	}
	if validationKey != i.retryDependencies(manifestPath) {
		return item, "", retryOnTimerError{fmt.Errorf("SobesTech dependencies changed during result validation")}
	}
	if err != nil {
		return item, "", err
	}
	if valid {
		item.Status = "already-processed"
		saved := newReceipt(manifest, manifestPath, expectedVideo, videoInfo, stagingPath, item.Status, i.Now())
		saved.DependencyKey = validationKey
		if err := writeJSONAtomic(receiptPath, saved); err != nil {
			return item, "", err
		}
		return item, "already-processed", nil
	}
	if hadPublishedResult {
		return item, "", fmt.Errorf("previously processed SobesTech result is missing; restore or inspect the published result")
	}
	if job, status, found := findJob(i.Config, stagingPath); found {
		item.JobID = job.ID
		item.Status = status
		saved := newReceipt(manifest, manifestPath, expectedVideo, videoInfo, stagingPath, status, i.Now())
		saved.JobID = job.ID
		saved.Error = job.Error
		if err := writeJSONAtomic(receiptPath, saved); err != nil {
			return item, "", err
		}
		return item, "tracked", nil
	}

	sourceHash, err := ensureStagingCopy(expectedVideo, stagingPath, videoInfo)
	if err != nil {
		return item, "", err
	}
	saved := newReceipt(manifest, manifestPath, expectedVideo, videoInfo, stagingPath, "staged", i.Now())
	saved.SourceSHA256 = sourceHash
	saved.ManifestSHA256 = manifestHash
	sourceIdentity, err := media.IdentifyFile(videoInfo)
	if err != nil {
		return item, "", err
	}
	stagingIdentity, err := media.InspectFileIdentity(stagingPath)
	if err != nil {
		return item, "", err
	}
	saved.SourceIdentity = &sourceIdentity
	saved.StagingIdentity = &stagingIdentity
	if err := writeJSONAtomic(receiptPath, saved); err != nil {
		return item, "", err
	}
	if i.Prompt == nil {
		return item, "", retryOnTimerError{fmt.Errorf("SobesTech prompt launcher is not configured")}
	}
	if err := i.Prompt(stagingPath, receiptID(receiptPath)); err != nil {
		return item, "", retryOnTimerError{fmt.Errorf("open SobesTech processing prompt: %w", err)}
	}
	saved.Status = "prompted"
	saved.UpdatedAt = i.Now()
	if err := writeJSONAtomic(receiptPath, saved); err != nil {
		return item, "", err
	}
	item.Status = "prompted"
	return item, "prompted", nil
}

func (i Importer) stagingPath(sourcePath string) (string, error) {
	stem := strings.TrimSuffix(filepath.Base(sourcePath), filepath.Ext(sourcePath))
	match := recordingTimestampPattern.FindStringSubmatch(stem)
	if len(match) != 3 {
		return "", fmt.Errorf("SobesTech filename has no supported completion timestamp: %s", filepath.Base(sourcePath))
	}
	return filepath.Join(i.Config.AllowedInputDir, match[1]+" "+match[2]+".mp4"), nil
}

func (i Importer) receiptPath(manifest sourceManifest, sourcePath string, info os.FileInfo) string {
	identity := fmt.Sprintf("%s\x00%s\x00%d\x00%d", manifest.ID, sourcePath, info.Size(), info.ModTime().UnixNano())
	digest := sha256.Sum256([]byte(identity))
	return filepath.Join(i.Config.SobesTechReceiptsDir(), fmt.Sprintf("%x.json", digest[:12]))
}

func (i Importer) retryReceiptPath(manifestPath string) (string, error) {
	info, err := os.Stat(manifestPath)
	if err != nil {
		return "", fmt.Errorf("inspect SobesTech manifest for retry state: %w", err)
	}
	identity := fmt.Sprintf("%s\x00%d\x00%d", manifestPath, info.Size(), info.ModTime().UnixNano())
	digest := sha256.Sum256([]byte(identity))
	return filepath.Join(i.Config.SobesTechReceiptsDir(), fmt.Sprintf("retry-%x.json", digest[:12])), nil
}

// Use cheap dependency metadata for retry eligibility, never probe or hash media here.
func (i Importer) retryDependencies(manifestPath string) string {
	h := sha256.New()
	videoPath := strings.TrimSuffix(manifestPath, filepath.Ext(manifestPath)) + ".mp4"
	paths := []string{manifestPath, videoPath}
	for _, command := range []string{i.Config.FFprobeCommand, i.Config.PromptCommand, i.Config.FFmpegCommand} {
		resolved, err := exec.LookPath(command)
		fmt.Fprintf(h, "%q:%q:%v\n", command, resolved, err)
		if err == nil {
			paths = append(paths, resolved)
		}
	}
	if staging, err := i.stagingPath(videoPath); err == nil {
		finalDir := filepath.Join(i.Config.OutputDir, strings.TrimSuffix(filepath.Base(staging), filepath.Ext(staging)))
		paths = append(paths, staging, filepath.Join(finalDir, "manifest.json"), filepath.Join(finalDir, "recording.mp4"), filepath.Join(finalDir, "transcript.md"))
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		fmt.Fprintf(h, "%q:", path)
		if err != nil {
			fmt.Fprintf(h, "%v\n", err)
			continue
		}
		fmt.Fprintf(h, "%d:%d:%d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			fmt.Fprintf(h, ":%d:%d", stat.Dev, stat.Ino)
		}
		fmt.Fprintln(h)
	}
	fmt.Fprintf(h, "%d:%d:%d:%d:%d", i.Config.OutputWidth, i.Config.OutputHeight, i.Config.OutputFPS, i.Config.AudioBitrateKbps, i.Config.MaxOutputSizePercent)
	// Validation rules can change even when all recordings and tools stay the same.
	return fmt.Sprintf("%s:%x", dependencyValidationRevision, h.Sum(nil))
}

func classifyProbeError(err error) error {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, context.DeadlineExceeded) {
		return retryOnTimerError{err}
	}
	return err
}

func (i Importer) validExistingFinal(ctx context.Context, sourcePath, stagingPath string, sourceProbe media.Probe) (bool, error) {
	stem := strings.TrimSuffix(filepath.Base(stagingPath), filepath.Ext(stagingPath))
	finalDir := filepath.Join(i.Config.OutputDir, stem)
	if _, err := os.Stat(finalDir); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("inspect existing pipeline result: %w", err)
	}
	payload, err := os.ReadFile(filepath.Join(finalDir, "manifest.json"))
	if err != nil {
		return false, fmt.Errorf("existing pipeline result has no readable manifest: %w", err)
	}
	var saved finalManifest
	if err := json.Unmarshal(payload, &saved); err != nil {
		return false, fmt.Errorf("decode existing pipeline manifest: %w", err)
	}
	if filepath.Clean(saved.SourcePath) != filepath.Clean(stagingPath) {
		return false, fmt.Errorf("existing pipeline result uses a different source path")
	}
	bitrate := i.Config.AudioBitrateKbps
	expectedAudioTracks := saved.Compression.OutputAudioTracks
	edge := saved.Compression.EdgeTrim
	if saved.Version > edgeProofManifestVersion || (saved.Version < edgeProofManifestVersion && (edge != nil || saved.AudioVerification.RetainedRange != nil)) {
		return false, fmt.Errorf("unsupported existing pipeline result manifest version %d for the retained range", saved.Version)
	}
	currentProof := saved.Version == edgeProofManifestVersion
	requiresAudioProof := saved.Version >= audioProofManifestVersion
	if requiresAudioProof {
		if err := saved.Options.Validate(); err != nil {
			return false, fmt.Errorf("invalid existing pipeline processing options: %w", err)
		}
		sourceTracks := sourceProbe.AudioCount()
		merge := saved.Options.AudioMode == policy.AudioMerge
		expectedAudioTracks = sourceTracks
		if merge {
			expectedAudioTracks = 1
		}
		proof := saved.AudioVerification
		if saved.Compression.AudioMode != saved.Options.AudioMode || saved.Compression.SourceAudioTracks != sourceTracks ||
			saved.Compression.OutputAudioTracks != expectedAudioTracks || proof.Merge != merge ||
			proof.SourceTracks != sourceTracks || proof.OutputTracks != expectedAudioTracks {
			return false, fmt.Errorf("existing pipeline audio verification does not cover the selected tracks")
		}
		bitrate = saved.Compression.AudioBitrateKbps
		if bitrate < 32 || bitrate > 320 {
			return false, fmt.Errorf("invalid existing pipeline AAC bitrate %d", bitrate)
		}
		if currentProof {
			if saved.Options.TranscriptOnly || !sourceProbe.MatchesStored(saved.SourceProbe, false) {
				return false, fmt.Errorf("existing pipeline source probe or processing mode differs from its manifest")
			}
			var retained media.EdgeRange
			if edge != nil {
				retained = *edge
				if !retained.Trimmed() || saved.VideoPlaybackSHA256 == "" || saved.VideoPlaybackSHA256 != proof.OutputSHA256 {
					return false, fmt.Errorf("trimmed existing pipeline result has no matching video playback proof")
				}
			}
			if err := proof.ValidateRange(retained); err != nil {
				return false, fmt.Errorf("verify existing pipeline retained range: %w", err)
			}
		}
	} else {
		if !sourceProbe.MatchesStored(saved.SourceProbe, true) {
			return false, fmt.Errorf("existing pipeline source probe differs from its legacy manifest")
		}
		expectedOptions := policy.Options{DeleteSource: true, AudioMode: policy.AudioPreserve}
		if saved.Options != expectedOptions {
			return false, fmt.Errorf("existing pipeline result uses different legacy processing options")
		}
	}
	videoPath := filepath.Join(finalDir, "recording.mp4")
	actualOutput, err := i.Probe(ctx, i.Config.FFprobeCommand, videoPath)
	if err != nil {
		return false, fmt.Errorf("probe existing pipeline video: %w", classifyProbeError(err))
	}
	if (!requiresAudioProof || currentProof) && !actualOutput.MatchesStored(saved.OutputProbe, !currentProof) {
		return false, fmt.Errorf("existing pipeline output probe differs from its manifest")
	}
	if err := media.ValidateCompressedRange(sourceProbe, actualOutput, i.Config.OutputWidth, i.Config.OutputHeight, i.Config.OutputFPS, bitrate, expectedAudioTracks, edge); err != nil {
		return false, fmt.Errorf("validate existing pipeline video: %w", err)
	}
	if err := media.ValidateSizeLimit(sourceProbe, actualOutput, i.Config.MaxOutputSizePercent); err != nil {
		return false, fmt.Errorf("validate existing pipeline video: %w", err)
	}
	transcriptInfo, err := os.Stat(filepath.Join(finalDir, "transcript.md"))
	if err != nil || !transcriptInfo.Mode().IsRegular() || transcriptInfo.Size() == 0 {
		return false, fmt.Errorf("existing pipeline transcript is unavailable")
	}
	if requiresAudioProof {
		if err := saved.AudioVerification.ValidateSource(ctx, sourcePath); err != nil {
			return false, fmt.Errorf("verify existing pipeline result against the SobesTech source: %w", err)
		}
		if err := saved.AudioVerification.ValidateOutput(ctx, videoPath); err != nil {
			return false, fmt.Errorf("verify existing pipeline output: %w", err)
		}
	}
	return true, nil
}

func discoverManifests(root string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type().IsRegular() && strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan SobesTech recordings: %w", err)
	}
	sort.Strings(paths)
	return paths, nil
}

func findJob(cfg config.Config, stagingPath string) (jobqueue.Job, string, bool) {
	for _, location := range []struct {
		dir    string
		status string
	}{
		{dir: cfg.QueueDir(), status: "queued"},
		{dir: cfg.DoneDir(), status: "done"},
		{dir: cfg.FailedDir(), status: "failed"},
	} {
		entries, err := os.ReadDir(location.dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			job, err := jobqueue.Read(filepath.Join(location.dir, entry.Name()))
			if err == nil && filepath.Clean(job.Path) == filepath.Clean(stagingPath) {
				return job, location.status, true
			}
		}
	}
	return jobqueue.Job{}, "", false
}

func ensureStagingCopy(sourcePath, stagingPath string, expected os.FileInfo) (string, error) {
	if info, err := os.Stat(stagingPath); err == nil {
		if !info.Mode().IsRegular() || info.Size() != expected.Size() {
			return "", fmt.Errorf("SobesTech staging collision at %s", stagingPath)
		}
		sourceHash, err := hashFile(sourcePath)
		if err != nil {
			return "", err
		}
		stagingHash, err := hashFile(stagingPath)
		if err != nil {
			return "", err
		}
		if sourceHash != stagingHash {
			return "", fmt.Errorf("SobesTech staging content differs at %s", stagingPath)
		}
		return sourceHash, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect SobesTech staging path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(stagingPath), 0o700); err != nil {
		return "", fmt.Errorf("create SobesTech staging directory: %w", err)
	}
	input, err := os.Open(sourcePath)
	if err != nil {
		return "", fmt.Errorf("open SobesTech video: %w", err)
	}
	defer input.Close()
	temp, err := os.CreateTemp(filepath.Dir(stagingPath), ".sobestech-import-*.mp4")
	if err != nil {
		return "", fmt.Errorf("create SobesTech staging file: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return "", fmt.Errorf("secure SobesTech staging file: %w", err)
	}
	hasher := sha256.New()
	copied, copyErr := io.Copy(io.MultiWriter(temp, hasher), input)
	if copyErr == nil {
		copyErr = temp.Sync()
	}
	closeErr := temp.Close()
	if copyErr != nil {
		return "", fmt.Errorf("copy SobesTech video: %w", copyErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("close SobesTech staging file: %w", closeErr)
	}
	current, err := os.Lstat(sourcePath)
	if err != nil || !os.SameFile(current, expected) || current.Size() != expected.Size() || !current.ModTime().Equal(expected.ModTime()) || copied != expected.Size() {
		return "", fmt.Errorf("SobesTech video changed during import")
	}
	if err := os.Rename(tempPath, stagingPath); err != nil {
		return "", fmt.Errorf("publish SobesTech staging file: %w", err)
	}
	return fmt.Sprintf("%x", hasher.Sum(nil)), nil
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s for hashing: %w", path, err)
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	return fmt.Sprintf("%x", hasher.Sum(nil)), nil
}

func newReceipt(manifest sourceManifest, manifestPath, sourcePath string, info os.FileInfo, stagingPath, status string, now time.Time) receipt {
	return receipt{
		Version:              receiptVersion,
		SourceID:             manifest.ID,
		SourcePath:           sourcePath,
		ManifestPath:         manifestPath,
		SourceSizeBytes:      info.Size(),
		SourceModifiedAtNano: info.ModTime().UnixNano(),
		StagingPath:          stagingPath,
		Status:               status,
		UpdatedAt:            now,
	}
}

func readReceipt(path string) (receipt, bool) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return receipt{}, false
	}
	var saved receipt
	if json.Unmarshal(payload, &saved) != nil || saved.Version != receiptVersion {
		return receipt{}, false
	}
	return saved, true
}

func writeJSONAtomic(path string, value any) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode SobesTech receipt: %w", err)
	}
	payload = append(payload, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create SobesTech receipt parent: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".receipt-*.json")
	if err != nil {
		return fmt.Errorf("create SobesTech receipt: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err == nil {
		_, err = temp.Write(payload)
	}
	if err == nil {
		err = temp.Sync()
	}
	closeErr := temp.Close()
	if err != nil {
		return fmt.Errorf("write SobesTech receipt: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close SobesTech receipt: %w", closeErr)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish SobesTech receipt: %w", err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open SobesTech receipt directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync SobesTech receipt directory: %w", err)
	}
	return nil
}

func acquireLock(path string) (*os.File, bool, error) {
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open SobesTech importer lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock SobesTech importer: %w", err)
	}
	return lock, true, nil
}
