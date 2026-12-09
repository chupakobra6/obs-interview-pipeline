package sobestech

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/media"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
	"github.com/chupakobra6/obs-interview-pipeline/internal/processor"
	jobqueue "github.com/chupakobra6/obs-interview-pipeline/internal/queue"
)

var validReceiptID = regexp.MustCompile(`^[a-f0-9]{24}$`)

func receiptID(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".json")
}

// Enqueue records the choice made in the SobesTech prompt. A manual enqueue
// of the same file never confers authority to remove the app's original.
func Enqueue(cfg config.Config, id, stagingPath string, options policy.Options) (jobqueue.Job, error) {
	if !validReceiptID.MatchString(id) || options.TranscriptOnly {
		return jobqueue.Job{}, fmt.Errorf("invalid SobesTech receipt or processing mode")
	}
	saved, ok := readReceipt(filepath.Join(cfg.SobesTechReceiptsDir(), id+".json"))
	if !ok || (saved.Status != "staged" && saved.Status != "prompted" && saved.Status != "queued" && saved.Status != "done" && saved.Status != "failed") ||
		saved.StagingPath != stagingPath || saved.StagingIdentity == nil || saved.SourceIdentity == nil || saved.SourceSHA256 == "" || saved.ManifestSHA256 == "" {
		return jobqueue.Job{}, fmt.Errorf("SobesTech receipt does not identify this staging copy")
	}
	choice := jobqueue.SobesTechChoice{ReceiptID: id, DeleteOriginal: options.DeleteSource}
	// The copy is disposable even when the accepted job keeps the original.
	options.DeleteSource = true
	return jobqueue.EnqueueSobesTech(cfg, stagingPath, options, choice, *saved.StagingIdentity)
}

func (i Importer) cleanupReceiptPath(manifestPath string) string {
	digest := sha256.Sum256([]byte(manifestPath))
	return filepath.Join(i.Config.SobesTechReceiptsDir(), fmt.Sprintf("cleanup-%x.json", digest[:12]))
}

func (i Importer) holdingDir(manifestPath string) string {
	return ".obs-interview-" + receiptID(i.cleanupReceiptPath(manifestPath))
}

func (i Importer) openRecordingDir(sourcePath string) (*os.Root, error) {
	relativeDir, err := filepath.Rel(i.Config.SobesTechInputDir, filepath.Dir(sourcePath))
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(i.Config.SobesTechInputDir)
	if err != nil {
		return nil, fmt.Errorf("open SobesTech recordings root: %w", err)
	}
	defer root.Close()
	dir, err := root.OpenRoot(relativeDir)
	if err != nil {
		return nil, fmt.Errorf("open SobesTech recording directory: %w", err)
	}
	return dir, nil
}

func (i Importer) restoreInterruptedCleanup(saved receipt) error {
	dir, err := i.openRecordingDir(saved.SourcePath)
	if err != nil {
		return err
	}
	defer dir.Close()
	return restoreHeldFile(dir, i.holdingDir(saved.ManifestPath), filepath.Base(saved.SourcePath))
}

// Restore without overwriting an unrelated original, including after a crash
// between linking the captured file back and removing its holding link.
func restoreHeldFile(dir *os.Root, holding, original string) error {
	info, err := dir.Lstat(holding)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return fmt.Errorf("inspect SobesTech holding directory %s: %v", holding, err)
	}
	captured := filepath.Join(holding, "original")
	if held, err := dir.Lstat(captured); err == nil {
		if err := dir.Link(captured, original); err != nil {
			current, statErr := dir.Lstat(original)
			if !errors.Is(err, os.ErrExist) || statErr != nil || !os.SameFile(current, held) {
				return fmt.Errorf("SobesTech original left recoverable at %s: %w", filepath.Join(dir.Name(), captured), err)
			}
		}
		if err := syncRecordingDir(dir); err != nil {
			return err
		}
		if err := dir.Remove(captured); err != nil {
			return fmt.Errorf("remove restored holding link: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect interrupted SobesTech cleanup: %w", err)
	}
	if err := dir.Remove(holding); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove empty SobesTech holding directory: %w", err)
	}
	return nil
}

func syncRecordingDir(dir *os.Root) error {
	handle, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

func (i Importer) cleanupReady(job jobqueue.Job) (bool, error) {
	// The worker publishes the terminal receipt before removing the pending
	// one. Wait for that handoff, even if Lookup already reports "done".
	path := filepath.Join(i.Config.QueueDir(), job.ID+".json")
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("inspect pending SobesTech job: %w", err)
	}
	done, err := os.Open(i.Config.DoneDir())
	if err != nil {
		return false, fmt.Errorf("open SobesTech completed jobs: %w", err)
	}
	defer done.Close()
	if err := done.Sync(); err != nil {
		return false, fmt.Errorf("sync SobesTech completed jobs: %w", err)
	}
	return true, nil
}

func (i Importer) cleanupOriginal(ctx context.Context, saved receipt, job jobqueue.Job, manifestHash string) error {
	if saved.ManifestSHA256 != manifestHash || saved.SourceSHA256 == "" || job.Source == nil || *job.Source != *saved.StagingIdentity ||
		job.Path != saved.StagingPath || !job.Options.DeleteSource || job.Options.TranscriptOnly || job.Output == nil || job.Error != "" || job.FinishedAt.IsZero() {
		return fmt.Errorf("original kept: the completed job no longer matches the imported recording")
	}
	finalDir := filepath.Join(i.Config.OutputDir, strings.TrimSuffix(filepath.Base(job.Path), filepath.Ext(job.Path)))
	expected := jobqueue.Output{
		FinalDir: finalDir, VideoPath: filepath.Join(finalDir, "recording.mp4"),
		TranscriptPath: filepath.Join(finalDir, "transcript.md"), ManifestPath: filepath.Join(finalDir, "manifest.json"),
	}
	if *job.Output != expected {
		return fmt.Errorf("original kept: completed job does not point to the expected outputs")
	}
	outputPaths := []string{finalDir, expected.VideoPath, expected.TranscriptPath, expected.ManifestPath}
	outputInfo := make([]os.FileInfo, len(outputPaths))
	for index, path := range outputPaths {
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect published SobesTech result: %w", err)
		}
		if (index == 0 && !info.IsDir()) || (index > 0 && !info.Mode().IsRegular()) {
			return fmt.Errorf("original kept: invalid published SobesTech result at %s", path)
		}
		outputInfo[index] = info
	}
	pipeline := processor.New(i.Config)
	pipeline.Probe = processor.ProbeFunc(i.Probe)
	result, err := pipeline.VerifyPublishedCompression(ctx, job.Path, finalDir, job.Options, *job.Source)
	if err != nil {
		return fmt.Errorf("original kept: verify published SobesTech result: %w", classifyProbeError(err))
	}
	if result.AudioVerification.SourceSHA256 != saved.SourceSHA256 {
		return fmt.Errorf("original kept: verified video was produced from different source bytes")
	}

	// Use a directory handle so a replaced ancestor cannot redirect deletion.
	dir, err := i.openRecordingDir(saved.SourcePath)
	if err != nil {
		return fmt.Errorf("open SobesTech recording directory: %w", err)
	}
	defer dir.Close()

	name := filepath.Base(saved.SourcePath)
	file, err := dir.Open(name)
	if err != nil {
		return fmt.Errorf("open SobesTech original: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	identity, err := media.IdentifyFile(info)
	if err != nil || identity != *saved.SourceIdentity {
		return fmt.Errorf("original kept: SobesTech recording identity changed")
	}
	sourceHash, err := media.ReaderSHA256(ctx, file)
	if err != nil {
		return fmt.Errorf("hash SobesTech original: %w", err)
	}
	if sourceHash != saved.SourceSHA256 {
		return fmt.Errorf("original kept: SobesTech recording content changed")
	}
	manifestBytes, err := dir.ReadFile(filepath.Base(saved.ManifestPath))
	if err != nil {
		return fmt.Errorf("read SobesTech completion manifest before deletion: %w", err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(manifestBytes)) != manifestHash {
		return fmt.Errorf("original kept: SobesTech completion manifest changed")
	}

	// Publish intent before unlink so an interrupted run recognizes the
	// remaining completion JSON. If the MP4 is still present, always reverify.
	verified := saved
	verified.Status = "cleanup-verified"
	if err := writeJSONAtomic(i.cleanupReceiptPath(saved.ManifestPath), verified); err != nil {
		return err
	}
	for index, path := range outputPaths {
		current, err := os.Lstat(path)
		if err != nil || !os.SameFile(current, outputInfo[index]) || current.Size() != outputInfo[index].Size() || !current.ModTime().Equal(outputInfo[index].ModTime()) {
			return fmt.Errorf("original kept: published SobesTech result changed during verification")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return removeVerifiedOriginal(dir, i.holdingDir(saved.ManifestPath), name, *saved.SourceIdentity)
}

// Rename captures the actual directory entry in a private location. Checking
// the pathname and then unlinking it would risk deleting a concurrent replacement.
func removeVerifiedOriginal(dir *os.Root, holding, name string, expected media.FileIdentity) error {
	current, err := dir.Lstat(name)
	if err != nil {
		return fmt.Errorf("inspect SobesTech original before deletion: %w", err)
	}
	identity, err := media.IdentifyFile(current)
	if err != nil || identity != expected {
		return fmt.Errorf("original kept: SobesTech recording changed before deletion")
	}
	if err := dir.Mkdir(holding, 0o700); err != nil {
		return retryOnTimerError{fmt.Errorf("create SobesTech holding directory: %w", err)}
	}
	captured := filepath.Join(holding, "original")
	if err := dir.Rename(name, captured); err != nil {
		return errors.Join(retryOnTimerError{fmt.Errorf("capture verified SobesTech original: %w", err)}, dir.Remove(holding))
	}
	current, err = dir.Lstat(captured)
	if err == nil {
		identity, err = media.IdentifyFile(current)
	}
	if err != nil || identity != expected {
		return errors.Join(fmt.Errorf("original kept: captured SobesTech recording changed"), restoreHeldFile(dir, holding, name))
	}
	if err := dir.Remove(captured); err != nil {
		return errors.Join(retryOnTimerError{fmt.Errorf("remove verified SobesTech original: %w", err)}, restoreHeldFile(dir, holding, name))
	}
	if err := dir.Remove(holding); err != nil {
		return err
	}
	return syncRecordingDir(dir)
}
