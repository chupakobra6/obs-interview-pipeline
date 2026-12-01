package process

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Group keeps its leader unreaped until callers have finished signaling.
// The OS cannot recycle that PID for another group while we retain it.
type Group struct {
	mu      sync.Mutex
	leader  *exec.Cmd
	release *os.File
}

// Prepare joins a CommandContext command to a fresh, owned group.
// Close the returned group after the command has been waited on.
func Prepare(cmd *exec.Cmd) (*Group, error) {
	input, release, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create process group pipe: %w", err)
	}
	defer input.Close()
	leader := exec.Command("/bin/cat")
	leader.Stdin = input
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Start(); err != nil {
		release.Close()
		return nil, fmt.Errorf("start process group leader: %w", err)
	}
	group := &Group{leader: leader, release: release}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: leader.Process.Pid}
	cmd.Cancel = group.Kill
	cmd.WaitDelay = 2 * time.Second
	return group, nil
}

// Kill signals the group while its leader still reserves the group ID.
func (g *Group) Kill() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.leader == nil {
		return os.ErrProcessDone
	}
	if err := syscall.Kill(-g.leader.Process.Pid, syscall.SIGKILL); err != syscall.ESRCH {
		return err
	}
	return os.ErrProcessDone
}

// Close releases the group leader once callers have stopped using the group.
func (g *Group) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.leader == nil {
		return
	}
	_ = g.release.Close()
	_ = g.leader.Wait()
	g.leader = nil
}

// CombinedOutput captures output and stops remaining members of the group.
func CombinedOutput(cmd *exec.Cmd) ([]byte, error) {
	group, err := Prepare(cmd)
	if err != nil {
		return nil, err
	}
	defer group.Close()
	output, err := cmd.CombinedOutput()
	if cmd.Process != nil {
		_ = group.Kill()
	}
	return output, err
}
