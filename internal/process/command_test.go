package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestGroupRetainsLeaderUntilCleanup(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "/usr/bin/true")
	group, err := Prepare(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer group.Close()
	leader := group.leader.Process
	if err = cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr.Pgid != leader.Pid {
		t.Fatal("command did not use the owned group")
	}
	if err = leader.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("group leader was released while cleanup could still signal it: %v", err)
	}
	group.Close()
	if err = cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("cancel tried to signal the released group: %v", err)
	}
}
