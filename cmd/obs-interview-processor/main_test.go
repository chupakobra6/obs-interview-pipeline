package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chupakobra6/obs-interview-pipeline/internal/config"
	"github.com/chupakobra6/obs-interview-pipeline/internal/policy"
	jobqueue "github.com/chupakobra6/obs-interview-pipeline/internal/queue"
)

func TestInstallHelpAndUnknownArgumentsDoNotInstall(t *testing.T) {
	for _, tt := range []struct {
		arg  string
		code int
		msg  string
	}{
		{"--help", 0, "Usage of install"},
		{"--config", 2, "flag provided but not defined"},
		{"unexpected", 2, "install takes no positional arguments"},
	} {
		t.Run(tt.arg, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := run([]string{"install", tt.arg}, io.Discard, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.msg) {
				t.Fatalf("exit %d, stderr %q; want %d with %q", code, stderr.String(), tt.code, tt.msg)
			}
		})
	}
}

func TestIsolatedInstallReportsRegistrationFailureAndRecovers(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("OBS helpers require macOS")
	}
	home := t.TempDir()
	cfg := config.Default(home)
	failure := errors.New("launchctl fixture refused enable")
	var output bytes.Buffer
	refuseEnable := func(args ...string) ([]byte, error) {
		if args[0] == "enable" {
			return []byte("service disabled"), failure
		}
		return nil, nil
	}
	if err := install(home, &output, refuseEnable); !errors.Is(err, failure) || !strings.Contains(err.Error(), config.LaunchAgentLabel) {
		t.Fatalf("enable failure not attributed to the worker: %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("failed install reported success: %q", output.String())
	}

	var registrations []string
	stageLaunch := func(args ...string) ([]byte, error) {
		registrations = append(registrations, args[0])
		if args[0] == "bootstrap" {
			if out, err := exec.Command("/usr/bin/plutil", "-lint", args[2]).CombinedOutput(); err != nil {
				return out, err
			}
		}
		return nil, nil
	}
	if err := install(home, &output, stageLaunch); err != nil {
		t.Fatal(err)
	}
	want := []string{"bootout", "bootstrap", "enable", "bootout", "bootstrap", "enable"}
	if !reflect.DeepEqual(registrations, want) {
		t.Fatalf("registration calls = %v; want %v", registrations, want)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkInstalledBuilds(cfg, executable); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{cfg.NotifierCommand, cfg.PromptCommand} {
		if out, err := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", applicationPath(command)).CombinedOutput(); err != nil {
			t.Fatalf("verify helper signature: %v: %s", err, out)
		}
	}
	hook, err := os.ReadFile(filepath.Join(home, "Library", "Application Support", "obs-studio", "scripts", "obs_interview_hook.lua"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{installedWorkerPath(cfg), config.DefaultPath(home), processorErrorLogPath(cfg)} {
		if !strings.Contains(string(hook), luaEscape(expected)) {
			t.Fatalf("installed hook misses the prepared path %q", expected)
		}
	}
}

func TestDoctorCancellationStopsHarvestBuild(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default(root)
	cfg.TelegramHarvestRoot = root
	makefile := "build:\n\t@/bin/sh compiler.sh\n"
	compiler := "printf 'started\\n' > compiler.started\nexec /bin/sleep 2\n"
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(makefile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "compiler.sh"), []byte(compiler), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var report bytes.Buffer
	var doctorErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		doctorErr = doctor(ctx, cfg, &report)
	}()
	defer func() {
		cancel()
		<-done
	}()
	for deadline := time.Now().Add(4 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(root, "compiler.started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("doctor did not start its compiler fixture")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(800 * time.Millisecond):
		t.Fatal("doctor waited for the canceled compiler")
	}
	if doctorErr == nil || !strings.Contains(report.String(), "context canceled") || strings.Contains(report.String(), "telegram-harvest-asr") {
		t.Fatalf("doctor reported the wrong state after cancellation: %v, %s", doctorErr, report.String())
	}
}

func TestQueueCommandsShareLockAndDoNotReplayFinishedJob(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.Notifications = false
	cfgPath := filepath.Join(home, "config.json")
	if err := config.Write(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	recording := filepath.Join(home, "recording.mp4")
	if err := os.WriteFile(recording, []byte("synthetic recording"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	call := func(command string, positional ...string) (int, string, string) {
		stdout.Reset()
		stderr.Reset()
		code := run(append([]string{command, "--config", cfgPath}, positional...), &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	if code, out, msg := call("status", "missing"); code != 1 || out != "" || !strings.Contains(msg, "not found") {
		t.Fatalf("missing status: %d %q %q", code, out, msg)
	}
	if _, err := os.Stat(cfg.StateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created state: %v", err)
	}
	if code, out, msg := call("status", "../missing"); code != 2 || out != "" || !strings.Contains(msg, "basename") {
		t.Fatalf("invalid status: %d %q %q", code, out, msg)
	}
	code, out, msg := call("enqueue", recording)
	var job jobqueue.Job
	if err := json.Unmarshal([]byte(out), &job); code != 0 || err != nil || job.ID == "" {
		t.Fatalf("enqueue: %d %q %q (%v)", code, out, msg, err)
	}
	checkStatus := func(want string) jobqueue.Status {
		t.Helper()
		code, out, msg := call("status", job.ID)
		var status jobqueue.Status
		if err := json.Unmarshal([]byte(out), &status); code != 0 || err != nil || status.Status != want || status.ID != job.ID || status.Path != recording {
			t.Fatalf("status wants %q: %d %q %q (%v)", want, code, out, msg, err)
		}
		return status
	}
	if err := jobqueue.WithLock(cfg, func() error {
		if code, out, msg := call("process", recording); code != 1 || out != "" || !strings.Contains(msg, "processor is busy") {
			t.Fatalf("busy process: %d %q %q", code, out, msg)
		}
		if code, out, msg := call("run-queue"); code != 0 || out != "" || msg != "" {
			t.Fatalf("busy worker: %d %q %q", code, out, msg)
		}
		checkStatus("queued")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	queuePath := filepath.Join(cfg.QueueDir(), job.ID+".json")
	payload, err := os.ReadFile(queuePath)
	if err != nil {
		t.Fatal(err)
	}
	job.Output = &jobqueue.Output{
		FinalDir: filepath.Join(cfg.OutputDir, "recording"), VideoPath: filepath.Join(cfg.OutputDir, "recording", "recording.mp4"),
		TranscriptPath: filepath.Join(cfg.OutputDir, "recording", "transcript.md"), ManifestPath: filepath.Join(cfg.OutputDir, "recording", "manifest.json"),
	}
	if err := jobqueue.Finish(cfg, queuePath, job, nil); err != nil {
		t.Fatal(err)
	}
	// Model an interruption after publishing the terminal receipt but before
	// removing the original queue entry. The dummy media cannot be processed.
	if err := os.WriteFile(queuePath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if status := checkStatus("done"); !reflect.DeepEqual(status.Output, job.Output) || status.FinishedAt.IsZero() {
		t.Fatalf("wrong success receipt: %+v", status)
	}
	if code, out, msg := call("run-queue"); code != 0 || out != "" || msg != "" {
		t.Fatalf("worker replayed completed job: %d %q %q", code, out, msg)
	}
	if _, err := os.Stat(queuePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queue entry still present: %v", err)
	}
	checkStatus("done")
}

func TestRunQueueBindsDeletionToTheRecordingSelectedAtEnqueue(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		deleteSource bool
		legacy       bool
		wantError    string
		wantProbe    bool
	}{
		{name: "replacement", deleteSource: true, wantError: "source changed after enqueue"},
		{name: "legacy deletion", deleteSource: true, legacy: true, wantError: "no source identity"},
		{name: "legacy keep-source", legacy: true, wantError: "probe source", wantProbe: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			home := t.TempDir()
			cfg := config.Default(home)
			cfg.Notifications = false
			cfg.FFprobeCommand = filepath.Join(home, "ffprobe")
			if err := os.MkdirAll(cfg.AllowedInputDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfg.FFprobeCommand, []byte("#!/bin/sh\n: > \"$0.started\"\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			cfgPath := filepath.Join(home, "config.json")
			if err := config.Write(cfgPath, cfg); err != nil {
				t.Fatal(err)
			}

			recording := filepath.Join(cfg.AllowedInputDir, "selected.mp4")
			if err := os.WriteFile(recording, []byte("selected recording"), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			args := []string{"enqueue", "--config", cfgPath, fmt.Sprintf("--delete-source=%t", scenario.deleteSource), recording}
			if code := run(args, &stdout, &stderr); code != 0 {
				t.Fatalf("enqueue: %d %q", code, stderr.String())
			}
			var job jobqueue.Job
			if err := json.Unmarshal(stdout.Bytes(), &job); err != nil {
				t.Fatal(err)
			}
			wantSource := "selected recording"
			if scenario.legacy {
				job.Source = nil
				payload, err := json.Marshal(job)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cfg.QueueDir(), job.ID+".json"), payload, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				// Write the replacement separately to guarantee it has a new inode.
				wantSource = "replacement recording"
				replacement := filepath.Join(cfg.AllowedInputDir, "replacement.mp4")
				if err := os.WriteFile(replacement, []byte(wantSource), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(replacement, recording); err != nil {
					t.Fatal(err)
				}
			}

			if err := runQueue(context.Background(), cfg, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			status, err := jobqueue.Lookup(cfg, job.ID)
			if err != nil || status.Status != "failed" || status.Path != recording || !strings.Contains(status.Error, scenario.wantError) {
				t.Fatalf("wrong failed receipt: %+v, %v", status, err)
			}
			if current, err := os.ReadFile(recording); err != nil || string(current) != wantSource {
				t.Fatalf("source was changed: %q, %v", current, err)
			}
			if _, err := os.Stat(cfg.FFprobeCommand + ".started"); scenario.wantProbe && err != nil || !scenario.wantProbe && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected probe activity (want %t): %v", scenario.wantProbe, err)
			}
		})
	}
}

func TestRunQueueIsolatesCorruptTerminalReceipt(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Notifications = false
	if err := os.MkdirAll(cfg.AllowedInputDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var jobs []jobqueue.Job
	for _, name := range []string{"first.mp4", "second.mp4"} {
		recording := filepath.Join(cfg.AllowedInputDir, name)
		if err := os.WriteFile(recording, []byte("synthetic recording"), 0o600); err != nil {
			t.Fatal(err)
		}
		job, err := jobqueue.Enqueue(cfg, recording, policy.Options{AudioMode: policy.AudioPreserve})
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
	}
	if err := os.MkdirAll(cfg.DoneDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	name := jobs[0].ID + ".json"
	terminal := filepath.Join(cfg.DoneDir(), name)
	const corrupt = `{"id":`
	if err := os.WriteFile(terminal, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	// The healthy queue entry is processed; its disposable input is not valid media.
	cfg.FFprobeCommand = filepath.Join(cfg.StateDir, "unavailable-probe")
	var stdout, stderr bytes.Buffer
	if err := runQueue(context.Background(), cfg, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout.String(), jobs[0].Path) || !strings.Contains(stdout.String(), jobs[1].Path) || !strings.Contains(stderr.String(), "quarantined") {
		t.Fatalf("unexpected processing, stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if payload, err := os.ReadFile(terminal); err != nil || string(payload) != corrupt {
		t.Fatalf("corrupt terminal receipt was changed: %q, %v", payload, err)
	}
	recovered, err := filepath.Glob(filepath.Join(cfg.StateDir, "queue-conflicts", "*", name))
	if err != nil || len(recovered) != 1 {
		t.Fatalf("quarantined queue records: %v, %v", recovered, err)
	}
	if payload, err := os.ReadFile(recovered[0]); err != nil || !bytes.Contains(payload, []byte(jobs[0].ID)) {
		t.Fatalf("quarantined queue record does not preserve the job: %q, %v", payload, err)
	}
	if status, err := jobqueue.Lookup(cfg, jobs[1].ID); err != nil || status.Status != "failed" || !strings.Contains(status.Error, "probe source") {
		t.Fatalf("unrelated job did not finish: %+v, %v", status, err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := runQueue(context.Background(), cfg, &stdout, &stderr); err != nil || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("next run repeated work or diagnostics: %v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
}

func TestRunQueueKeepsJobsPendingOnCancellation(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.Notifications = false
	cfg.FFprobeCommand = filepath.Join(home, "ffprobe")
	if err := os.MkdirAll(cfg.AllowedInputDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.FFprobeCommand, []byte("#!/bin/sh\n: > \"$0.started\"\nexec /bin/sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var jobs []jobqueue.Job
	for _, name := range []string{"first.mp4", "second.mp4"} {
		path := filepath.Join(cfg.AllowedInputDir, name)
		if err := os.WriteFile(path, []byte("synthetic recording"), 0o600); err != nil {
			t.Fatal(err)
		}
		job, err := jobqueue.Enqueue(cfg, path, policy.Options{AudioMode: policy.AudioPreserve})
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
	}
	checkStatuses := func(want string) {
		t.Helper()
		for _, job := range jobs {
			status, err := jobqueue.Lookup(cfg, job.ID)
			if err != nil || status.Status != want {
				t.Fatalf("job %s wants %q: %#v, %v", job.ID, want, status, err)
			}
		}
	}
	stoppedCtx, stop := context.WithCancel(context.Background())
	stop()
	var stdout bytes.Buffer
	if err := runQueue(stoppedCtx, cfg, &stdout, io.Discard); !errors.Is(err, context.Canceled) || stdout.Len() != 0 {
		t.Fatalf("already canceled worker attempted work: %v, %q", err, stdout.String())
	}
	checkStatuses("queued")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- runQueue(ctx, cfg, io.Discard, io.Discard) }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
waitForProbe:
	for {
		select {
		case err := <-finished:
			t.Fatalf("worker exited before cancellation: %v", err)
		case <-ctx.Done():
			t.Fatal("worker did not reach the probe")
		case <-ticker.C:
			if _, err := os.Stat(cfg.FFprobeCommand + ".started"); err == nil {
				break waitForProbe
			}
		}
	}
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted worker returned %v", err)
	}
	checkStatuses("queued")

	if err := os.WriteFile(cfg.FFprobeCommand, []byte("#!/bin/sh\necho 'synthetic probe failure' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := runQueue(context.Background(), cfg, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	checkStatuses("failed")
}

func TestCheckInstalledBuilds(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	local := filepath.Join(home, "local-processor")
	worker, importer := installedWorkerPath(cfg), installedImporterPath(cfg)
	if err := os.MkdirAll(filepath.Dir(worker), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{local, worker, importer} {
		if err := os.WriteFile(path, []byte("current build"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkInstalledBuilds(cfg, local); err != nil {
		t.Fatalf("identical builds rejected: %v", err)
	}
	if err := os.WriteFile(worker, []byte("changed build"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(importer); err != nil {
		t.Fatal(err)
	}
	err := checkInstalledBuilds(cfg, local)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), worker) || !strings.Contains(err.Error(), "differs") || !strings.Contains(err.Error(), importer) {
		t.Fatalf("mismatch and missing installation were not reported: %v", err)
	}
}

func TestOBSHookReportsPromptOutcome(t *testing.T) {
	lua, err := exec.LookPath("lua")
	if err != nil {
		t.Skip("Lua interpreter is not installed")
	}
	for _, name := range []string{"failure", "success", "missing worker", "missing recording", "unavailable log"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			worker := filepath.Join(root, "Worker's path")
			recording := filepath.Join(root, "Собес '1'.mp4")
			cfg := filepath.Join(root, "Custom 'config'.json")
			errorLog := filepath.Join(root, "processor-error.log")
			if name == "unavailable log" {
				errorLog = filepath.Join(root, "missing logs", "processor-error.log")
			}
			hook := strings.NewReplacer(
				"__PROCESSOR_PATH__", luaEscape(worker),
				"__CONFIG_PATH__", "/tmp/default.json",
				"__PROCESSOR_ERROR_LOG_PATH__", luaEscape(errorLog),
			).Replace(luaHookTemplate)
			hookPath := filepath.Join(root, "hook.lua")
			if err := os.WriteFile(hookPath, []byte(hook), 0o600); err != nil {
				t.Fatal(err)
			}
			if name != "missing recording" {
				if err := os.WriteFile(recording, []byte("fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			gate := filepath.Join(root, "gate")
			trace, finished := filepath.Join(root, "trace"), filepath.Join(root, "finished")
			t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0o600) })
			if name != "missing worker" {
				const helper = `#!/bin/sh
printf '%s\n' "$@" >> "$TRACE"
i=0
while [ ! -e "$GATE" ] && [ "$i" -lt 160 ]; do
    i=$((i + 1))
    /bin/sleep 0.05
done
[ -e "$GATE" ] || exit 70
printf 'private test stderr\n' >&2
printf 'finished\n' >> "$FINISHED"
exit "$RESULT"
`
				if err := os.WriteFile(worker, []byte(helper), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			result := "0"
			if name == "failure" {
				result = "42"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, lua, "-", hookPath, cfg, recording, name)
			command.Env = append(os.Environ(), "TRACE="+trace, "GATE="+gate, "FINISHED="+finished, "RESULT="+result)
			command.Stdin = strings.NewReader(`
local callback
obslua = {
    OBS_FRONTEND_EVENT_RECORDING_STOPPED = 1,
    LOG_INFO = 200,
    LOG_ERROR = 100,
    obs_data_get_string = function(settings, key) return settings[key] end,
    obs_frontend_add_event_callback = function(value) callback = value end,
    obs_frontend_get_last_recording = function() return arg[3] end,
    os_file_exists = function(path)
        local file = io.open(path, "r")
        if file then file:close(); return true end
        return false
    end,
    script_log = function(level, text) print(level .. ": " .. text) end,
}
if arg[4] == "missing worker" or arg[4] == "missing recording" then
    os.execute = function() error("guard reached the shell") end
end
dofile(arg[1])
script_load({processor_path = "/missing/old/worker", config_path = arg[2]})
callback(2)
callback(obslua.OBS_FRONTEND_EVENT_RECORDING_STOPPED)
`)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("callback did not return before the worker gate: %v: %s", err, output)
			}
			message := string(output)
			switch name {
			case "missing worker", "missing recording":
				want := "100: OBS Interview: prompt worker is missing"
				if name == "missing recording" {
					want = "100: OBS Interview: last recording file is missing"
				}
				if _, err := os.Stat(trace); !strings.Contains(message, want) || !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("guard did not stop dispatch: %s (%v)", message, err)
				}
				return
			case "unavailable log":
				if !strings.Contains(message, "100: ") || !strings.Contains(message, "processor-error.log") {
					t.Fatalf("unavailable diagnostics were not visible: %s", message)
				}
			default:
				if strings.Contains(message, "100: ") || !strings.Contains(message, "requested processing prompt") {
					t.Fatalf("incorrect dispatch report: %s", message)
				}
			}
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if got := readHookFile(t, finished); got != "finished\n" {
				t.Fatalf("worker did not finish exactly once: %q", got)
			}
			if got, want := readHookFile(t, trace), "prompt\n--config\n"+cfg+"\n"+recording+"\n"; got != want {
				t.Fatalf("worker arguments = %q; want %q", got, want)
			}
			if name == "failure" {
				line := readHookFile(t, errorLog)
				stamp, message, _ := strings.Cut(line, " ")
				if _, err := time.Parse(time.RFC3339, stamp); err != nil || !strings.HasSuffix(stamp, "Z") ||
					message != "OBS Interview: processing prompt failed (exit 42)\n" {
					t.Fatalf("invalid sanitized failure receipt: %q", line)
				}
			} else if output, err := os.ReadFile(errorLog); len(output) != 0 || (err != nil && !errors.Is(err, os.ErrNotExist)) {
				t.Fatalf("successful request left a failure receipt: %q, %v", output, err)
			}
			for _, private := range []string{recording, cfg, "private test stderr"} {
				if strings.Contains(message, private) {
					t.Fatal("OBS log included private fixture content")
				}
			}
		})
	}
}

func readHookFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if strings.HasSuffix(string(data), "\n") {
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("no complete receipt at %s: %v", filepath.Base(path), err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNotificationArgsOpenExactFolder(t *testing.T) {
	args := notificationArgs("Готово", "Видео готово", "/Users/igor/Movies/Interviews/Собес 1")
	joined := strings.Join(args, "\n")
	if !strings.Contains(joined, "--open-dir\n/Users/igor/Movies/Interviews/Собес 1") {
		t.Fatalf("notification target missing: %q", args)
	}
	if !strings.Contains(joined, "--title\nГотово\n--message\nВидео готово") {
		t.Fatalf("notification text missing: %q", args)
	}
}

func TestPromptArgsPassExactRecordingAndDefaults(t *testing.T) {
	got := promptArgs("/tmp/processor", "/tmp/config.json", "/Users/igor/Movies/Собес 1.mp4", true, "")
	want := []string{
		"--processor", "/tmp/processor",
		"--config", "/tmp/config.json",
		"--recording", "/Users/igor/Movies/Собес 1.mp4",
		"--delete-source-default", "true",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("promptArgs() = %#v, want %#v", got, want)
	}
	got = promptArgs("/tmp/processor", "/tmp/config.json", "/Users/igor/Movies/Собес 1.mp4", true, "receipt")
	if !reflect.DeepEqual(got, append(want, "--sobestech-receipt", "receipt")) {
		t.Fatalf("SobesTech prompt arguments = %#v", got)
	}
}

func TestLoadJobArgsUsesConfigDefaultAndExplicitChoices(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.DeleteSourceOnSuccess = true
	cfgPath := filepath.Join(home, "config.json")
	if err := config.Write(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	_, defaults, rest, err := loadJobArgs(home, "test", []string{"--config", cfgPath, "recording.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	if !defaults.DeleteSource || defaults.AudioMode != policy.AudioPreserve || !reflect.DeepEqual(rest, []string{"recording.mp4"}) {
		t.Fatalf("default options = %+v, rest = %#v", defaults, rest)
	}

	_, explicit, _, err := loadJobArgs(home, "test", []string{"--config", cfgPath, "--delete-source=false", "--audio-mode=merge", "recording.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	if explicit.DeleteSource || explicit.AudioMode != policy.AudioMerge {
		t.Fatalf("explicit options = %+v", explicit)
	}

	_, transcript, _, err := loadJobArgs(home, "test", []string{"--config", cfgPath, "--transcript-only", "recording.mp4"})
	if err != nil || transcript != (policy.Options{TranscriptOnly: true, DeleteSource: true}) {
		t.Fatalf("transcript-only options = %+v, error = %v", transcript, err)
	}
	for _, conflict := range []string{"--delete-source=false", "--audio-mode=merge"} {
		if _, _, _, err := loadJobArgs(home, "test", []string{"--config", cfgPath, "--transcript-only", conflict, "recording.mp4"}); err == nil {
			t.Fatalf("transcript-only accepted conflicting option %s", conflict)
		}
	}
}

func TestFrameModeJobArguments(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.json")
	if err := config.Write(cfgPath, config.Default(home)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args     []string
		interval int
	}{
		{[]string{"--frames-and-transcript"}, 10},
		{[]string{"--frames-and-transcript", "--frame-interval=30"}, 30},
	} {
		args := append([]string{"--config", cfgPath}, tc.args...)
		_, options, _, err := loadJobArgs(home, "enqueue", args)
		if err != nil || options != (policy.Options{DeleteSource: true, FrameIntervalSeconds: tc.interval}) {
			t.Fatalf("args %v: options %+v, error %v", tc.args, options, err)
		}
	}
	for _, args := range [][]string{
		{"--frame-interval=10"}, {"--frames-and-transcript", "--frame-interval=0"},
		{"--frames-and-transcript", "--frame-interval=20"}, {"--frames-and-transcript", "--transcript-only"},
		{"--frames-and-transcript", "--delete-source=false"}, {"--frames-and-transcript", "--audio-mode=merge"},
	} {
		for _, name := range []string{"enqueue", "process"} {
			if _, _, _, err := loadJobArgs(home, name, append([]string{"--config", cfgPath}, args...)); err == nil {
				t.Fatalf("%s accepted %v", name, args)
			}
		}
	}
	if _, _, _, err := loadJobArgs(home, "enqueue-sobestech", []string{"--config", cfgPath, "--frames-and-transcript"}); err == nil {
		t.Fatal("SobesTech accepted frame mode")
	}
}

func TestApplicationPath(t *testing.T) {
	command := "/Users/igor/Library/Application Support/obs-interview-pipeline/OBS Interview Notifier.app/Contents/MacOS/obs-interview-notifier"
	want := "/Users/igor/Library/Application Support/obs-interview-pipeline/OBS Interview Notifier.app"
	if got := applicationPath(command); got != want {
		t.Fatalf("applicationPath() = %q, want %q", got, want)
	}
}

func TestLaunchAgentWatchesQueueWithFallback(t *testing.T) {
	cfg := config.Default("/Users/igor")
	plist := launchAgentPlist("/tmp/processor", "/tmp/config.json", cfg)
	for _, expected := range []string{
		"<string>run-queue</string>",
		"<key>WatchPaths</key>\n  <array><string>" + xmlEscape(cfg.QueueDir()) + "</string></array>",
		"<key>RunAtLoad</key>\n  <true/>",
		"<key>StartInterval</key>\n  <integer>60</integer>",
		"<key>ProcessType</key>\n  <string>Interactive</string>",
	} {
		if !strings.Contains(plist, expected) {
			t.Fatalf("Worker LaunchAgent missing %q: %s", expected, plist)
		}
	}
	if strings.Contains(plist, "<key>QueueDirectories</key>") {
		t.Fatalf("Worker LaunchAgent keeps the process alive for a directory: %s", plist)
	}
}

func TestSobesTechLaunchAgentWatchesRecordingsWithFallback(t *testing.T) {
	cfg := config.Default("/Users/igor")
	plist := sobesTechLaunchAgentPlist("/tmp/processor", "/tmp/config.json", cfg)
	for _, expected := range []string{
		"<string>import-sobestech</string>",
		"<key>WatchPaths</key>",
		xmlEscape(cfg.SobesTechInputDir),
		"<key>StartInterval</key>\n  <integer>30</integer>",
		"<key>ProcessType</key>\n  <string>Interactive</string>",
	} {
		if !strings.Contains(plist, expected) {
			t.Fatalf("SobesTech LaunchAgent missing %q: %s", expected, plist)
		}
	}
}
