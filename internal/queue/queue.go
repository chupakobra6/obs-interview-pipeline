package queue

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/media"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
)

type Job struct {
	ID         string              `json:"id"`
	Path       string              `json:"path"`
	Options    policy.Options      `json:"options"`
	Source     *media.FileIdentity `json:"source_identity,omitempty"`
	SobesTech  *SobesTechChoice    `json:"sobestech,omitempty"`
	EnqueuedAt time.Time           `json:"enqueued_at"`
	FinishedAt time.Time           `json:"finished_at,omitempty"`
	Error      string              `json:"error,omitempty"`
	Output     *Output             `json:"output,omitempty"`
}

type SobesTechChoice struct {
	ReceiptID      string `json:"receipt_id"`
	DeleteOriginal bool   `json:"delete_original"`
}

type Output struct {
	FinalDir       string `json:"final_dir"`
	VideoPath      string `json:"video_path,omitempty"`
	TimelinePath   string `json:"timeline_path,omitempty"`
	TranscriptPath string `json:"transcript_path"`
	ManifestPath   string `json:"manifest_path"`
}

type Status struct {
	Status string `json:"status"`
	Job
}

var (
	ErrBusy            = errors.New("processor is busy; another process or queue worker holds the lock")
	ErrInvalidID       = errors.New("job ID must be a non-empty file basename")
	ErrReceiptConflict = errors.New("unreadable terminal job conflicts with pending work")
	errInvalidJob      = errors.New("invalid job receipt")
)

func Enqueue(cfg config.Config, inputPath string, options policy.Options) (Job, error) {
	if err := options.Validate(); err != nil {
		return Job{}, err
	}
	absPath, err := filepath.Abs(inputPath)
	if err != nil {
		return Job{}, fmt.Errorf("resolve recording path: %w", err)
	}
	identity, err := media.InspectFileIdentity(absPath)
	if err != nil {
		return Job{}, fmt.Errorf("identify recording before enqueue: %w", err)
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d", absPath, identity.ModifiedAtUnixNano, identity.SizeBytes)))
	id := fmt.Sprintf("%020d-%s", time.Now().UnixNano(), hex.EncodeToString(hash[:6]))
	job := Job{ID: id, Path: absPath, Options: options, Source: &identity, EnqueuedAt: time.Now()}
	if err := publishQueuedJob(cfg, job); err != nil {
		return Job{}, err
	}
	return job, nil
}

// EnqueueSobesTech gives the imported recording one queue ID even if the
// prompt is accidentally accepted twice or the enqueue response is lost.
func EnqueueSobesTech(cfg config.Config, path string, options policy.Options, choice SobesTechChoice, source media.FileIdentity) (Job, error) {
	if err := options.Validate(); err != nil {
		return Job{}, err
	}
	if options.WithoutVideo() || !options.DeleteSource {
		return Job{}, fmt.Errorf("invalid SobesTech processing options")
	}
	job := Job{ID: "sobestech-" + choice.ReceiptID, Path: path, Options: options, Source: &source, SobesTech: &choice, EnqueuedAt: time.Now()}
	if previous, err := existingSobesTechJob(cfg, job); !errors.Is(err, os.ErrNotExist) {
		return previous, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return Job{}, fmt.Errorf("inspect SobesTech staging copy: %w", err)
	}
	identity, err := media.IdentifyFile(info)
	if err != nil || identity != source {
		return Job{}, fmt.Errorf("SobesTech staging copy changed after import")
	}
	if err := publishQueuedJob(cfg, job); err != nil {
		if errors.Is(err, os.ErrExist) {
			return existingSobesTechJob(cfg, job)
		}
		return Job{}, err
	}
	return job, nil
}

func existingSobesTechJob(cfg config.Config, job Job) (Job, error) {
	previous, err := Lookup(cfg, job.ID)
	if err != nil {
		return Job{}, err
	}
	if previous.SobesTech == nil || *previous.SobesTech != *job.SobesTech || previous.Path != job.Path ||
		previous.Options != job.Options || previous.Source == nil || *previous.Source != *job.Source {
		return Job{}, fmt.Errorf("SobesTech receipt already has a different processing decision")
	}
	return previous.Job, nil
}

func publishQueuedJob(cfg config.Config, job Job) error {
	if err := os.MkdirAll(cfg.QueueDir(), 0o700); err != nil {
		return fmt.Errorf("create queue directory: %w", err)
	}
	// Stage outside the watched queue so an interrupted enqueue cannot wake
	// the worker for a partial file.
	tempPath, err := stageJSON(cfg.StateDir, job)
	if err != nil {
		return fmt.Errorf("stage queued job: %w", err)
	}
	defer os.Remove(tempPath)
	if err := os.Link(tempPath, filepath.Join(cfg.QueueDir(), job.ID+".json")); err != nil {
		return fmt.Errorf("publish queued job: %w", err)
	}
	return nil
}

func Pending(cfg config.Config) ([]string, error) {
	entries, err := os.ReadDir(cfg.QueueDir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read queue directory: %w", err)
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			paths = append(paths, filepath.Join(cfg.QueueDir(), entry.Name()))
		}
	}
	sort.Strings(paths)
	return paths, nil
}

func Read(path string) (Job, error) {
	job, err := readJob(path)
	if err != nil {
		return Job{}, err
	}
	if err := job.Options.Validate(); err != nil {
		return Job{}, fmt.Errorf("job options: %w", err)
	}
	if (job.Options.WithoutVideo() || job.SobesTech != nil) && job.Source == nil {
		return Job{}, fmt.Errorf("job has no required source identity")
	}
	if job.SobesTech != nil && job.Options.WithoutVideo() {
		return Job{}, fmt.Errorf("invalid SobesTech processing options")
	}
	return job, nil
}

func readJob(path string) (Job, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Job{}, fmt.Errorf("inspect job: %w", err)
	}
	if !info.Mode().IsRegular() {
		return Job{}, fmt.Errorf("%w: not a regular file", errInvalidJob)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return Job{}, fmt.Errorf("read job: %w", err)
	}
	var job Job
	if err := json.Unmarshal(payload, &job); err != nil {
		return Job{}, fmt.Errorf("%w: decode job: %w", errInvalidJob, err)
	}
	if strings.TrimSpace(job.ID) == "" || strings.TrimSpace(job.Path) == "" {
		return Job{}, fmt.Errorf("%w: missing id or path", errInvalidJob)
	}
	return job, nil
}

func Lookup(cfg config.Config, id string) (Status, error) {
	if id == "" || id == "." || id == ".." || id != strings.TrimSpace(id) || strings.ContainsAny(id, "/\\\x00") {
		return Status{}, ErrInvalidID
	}
	// Read the queue first: Finish publishes the receipt before removing the
	// queue entry, so a transition cannot look like a missing job.
	queued, queueErr := readStatus(cfg.QueueDir(), id, "queued")
	terminal, err := terminalStatus(cfg, id)
	if err == nil && queueErr == nil {
		if err := validateTerminalDecision(terminal.Job, queued.Job); err != nil {
			return Status{}, err
		}
	}
	if !errors.Is(err, os.ErrNotExist) {
		return terminal, err
	}
	if errors.Is(queueErr, os.ErrNotExist) {
		return Status{}, fmt.Errorf("job %q not found: %w", id, os.ErrNotExist)
	}
	return queued, queueErr
}

func terminalStatus(cfg config.Config, id string) (Status, error) {
	terminal, err := readStatus(cfg.DoneDir(), id, "done")
	if errors.Is(err, os.ErrNotExist) {
		terminal, err = readStatus(cfg.FailedDir(), id, "failed")
	} else if err == nil {
		if _, conflictErr := os.Lstat(filepath.Join(cfg.FailedDir(), id+".json")); conflictErr == nil {
			return Status{}, fmt.Errorf("%w: job %q has both done and failed receipts", errInvalidJob, id)
		} else if !errors.Is(conflictErr, os.ErrNotExist) {
			return Status{}, fmt.Errorf("inspect competing failed receipt: %w", conflictErr)
		}
	}
	if err != nil {
		return Status{}, err
	}
	if err := validateTerminalReceipt(terminal); err != nil {
		return Status{}, err
	}
	return terminal, nil
}

func validateTerminalReceipt(terminal Status) error {
	if terminal.FinishedAt.IsZero() {
		return fmt.Errorf("%w: terminal job %q has no completion time", errInvalidJob, terminal.ID)
	}
	if terminal.Status == "failed" {
		if strings.TrimSpace(terminal.Error) == "" || terminal.Output != nil {
			return fmt.Errorf("%w: failed job %q has no consistent error", errInvalidJob, terminal.ID)
		}
		return nil
	}
	if terminal.Error != "" {
		return fmt.Errorf("%w: completed job %q contains an error", errInvalidJob, terminal.ID)
	}
	if terminal.Output == nil {
		// Before outputs and source identities were recorded, a successful
		// receipt had only the scheduling decision and completion time.
		legacyOptions := terminal.Options == (policy.Options{}) || terminal.Options.Validate() == nil
		if terminal.Source == nil && terminal.SobesTech == nil && !terminal.Options.WithoutVideo() &&
			!terminal.EnqueuedAt.IsZero() && legacyOptions {
			return nil
		}
		return fmt.Errorf("%w: completed job %q has no output", errInvalidJob, terminal.ID)
	}
	if terminal.Options.Validate() != nil ||
		((terminal.Options.WithoutVideo() || terminal.SobesTech != nil) && terminal.Source == nil) ||
		(terminal.Options.WithoutVideo() && terminal.SobesTech != nil) ||
		strings.TrimSpace(terminal.Output.FinalDir) == "" || strings.TrimSpace(terminal.Output.TranscriptPath) == "" ||
		strings.TrimSpace(terminal.Output.ManifestPath) == "" ||
		(strings.TrimSpace(terminal.Output.VideoPath) == "") != terminal.Options.WithoutVideo() ||
		(strings.TrimSpace(terminal.Output.TimelinePath) != "") != (terminal.Options.FrameIntervalSeconds != 0) {
		return fmt.Errorf("%w: completed job %q has no consistent output", errInvalidJob, terminal.ID)
	}
	return nil
}

func readStatus(dir, id, state string) (Status, error) {
	// Failed receipts for rejected jobs can contain invalid processing options.
	job, err := readJob(filepath.Join(dir, id+".json"))
	if err != nil {
		return Status{}, fmt.Errorf("read %s receipt: %w", state, err)
	}
	if job.ID != id {
		return Status{}, fmt.Errorf("%w: %s receipt for job %q contains ID %q", errInvalidJob, state, id, job.ID)
	}
	return Status{Status: state, Job: job}, nil
}

// RemoveFinishedPending discards a queue entry left behind after its receipt
// was published. The worker calls it while holding the processor lock.
func RemoveFinishedPending(cfg config.Config, queuePath string) (bool, error) {
	id := strings.TrimSuffix(filepath.Base(queuePath), ".json")
	destination, err := verifyFinishedPending(cfg, queuePath, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if errors.Is(err, errInvalidJob) {
			quarantined, moveErr := quarantinePending(cfg, queuePath, id)
			if moveErr != nil {
				return false, errors.Join(err, moveErr)
			}
			return false, fmt.Errorf("%w: %w; pending job quarantined at %s", ErrReceiptConflict, err, quarantined)
		}
		return false, err
	}
	if err := syncDirectory(destination); err != nil {
		return false, err
	}
	if err := os.Remove(queuePath); err != nil {
		return false, fmt.Errorf("remove finished job from queue: %w", err)
	}
	return true, nil
}

func verifyFinishedPending(cfg config.Config, queuePath, id string) (string, error) {
	terminal, err := terminalStatus(cfg, id)
	if err != nil {
		return "", err
	}
	destination := cfg.FailedDir()
	if terminal.Status == "done" {
		destination = cfg.DoneDir()
		if terminal.Output == nil {
			return "", fmt.Errorf("%w: completed legacy job %q has no output proof to reconcile pending work", errInvalidJob, id)
		}
	}
	pending, err := readJob(queuePath)
	if err != nil {
		return "", err
	}
	if err := validateTerminalDecision(terminal.Job, pending); err != nil {
		return "", err
	}
	return destination, nil
}

func validateTerminalDecision(terminal, pending Job) error {
	if pending.ID != terminal.ID || pending.Path != terminal.Path || pending.Options != terminal.Options ||
		!reflect.DeepEqual(pending.Source, terminal.Source) || !reflect.DeepEqual(pending.SobesTech, terminal.SobesTech) {
		return fmt.Errorf("%w: terminal decision differs from pending job %q", errInvalidJob, terminal.ID)
	}
	return nil
}

// A damaged terminal receipt could describe completed destructive work. Keep
// both records for recovery rather than replaying the job or replacing the receipt.
func quarantinePending(cfg config.Config, queuePath, id string) (string, error) {
	root := filepath.Join(cfg.StateDir, "queue-conflicts")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create queue conflict root: %w", err)
	}
	dir, err := os.MkdirTemp(root, id+"-")
	if err != nil {
		return "", fmt.Errorf("create queue conflict directory: %w", err)
	}
	destination := filepath.Join(dir, filepath.Base(queuePath))
	if err := os.Rename(queuePath, destination); err != nil {
		_ = os.Remove(dir)
		return "", fmt.Errorf("quarantine conflicting job: %w", err)
	}
	return destination, nil
}

func Finish(cfg config.Config, queuePath string, job Job, runErr error) error {
	job.FinishedAt = time.Now()
	job.Error = ""
	destinationDir := cfg.DoneDir()
	if runErr != nil {
		destinationDir = cfg.FailedDir()
		job.Error = runErr.Error()
		job.Output = nil
	}
	if err := os.MkdirAll(destinationDir, 0o700); err != nil {
		return fmt.Errorf("create job destination: %w", err)
	}
	destination := filepath.Join(destinationDir, filepath.Base(queuePath))
	tempPath, err := stageJSON(destinationDir, job)
	if err != nil {
		return fmt.Errorf("stage job result: %w", err)
	}
	defer os.Remove(tempPath)
	if err := os.Link(tempPath, destination); err != nil {
		return fmt.Errorf("publish job result: %w", err)
	}
	if err := syncDirectory(destinationDir); err != nil {
		return err
	}
	if err := os.Remove(queuePath); err != nil {
		return fmt.Errorf("remove queued job: %w", err)
	}
	return nil
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open job result directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync job result directory: %w", err)
	}
	return nil
}

func WithLock(cfg config.Config, action func() error) error {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	lockPath := filepath.Join(cfg.StateDir, "processor.lock")
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open queue lock: %w", err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrBusy
		}
		return fmt.Errorf("lock queue: %w", err)
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return action()
}

func stageJSON(dir string, value any) (string, error) {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode job: %w", err)
	}
	payload = append(payload, '\n')
	file, err := os.CreateTemp(dir, ".job-*")
	if err != nil {
		return "", fmt.Errorf("create temporary job file: %w", err)
	}
	_, writeErr := file.Write(payload)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		_ = os.Remove(file.Name())
		return "", fmt.Errorf("write job: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(file.Name())
		return "", fmt.Errorf("close job: %w", closeErr)
	}
	return file.Name(), nil
}
