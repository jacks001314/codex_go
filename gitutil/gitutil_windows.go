//go:build windows

package gitutil

import (
	"fmt"
	"os/exec"
	"unsafe"

	"codex_go/envutil"
	"golang.org/x/sys/windows"
)

const jobObjectLimitKillOnJobClose = 0x2000

type gitProcessTree struct {
	cmd *exec.Cmd
	job windows.Handle
}

var assignGitProcessToJob = windows.AssignProcessToJobObject

func startGitTree(cmd *exec.Cmd, respawn func() *exec.Cmd) (*gitProcessTree, error) {
	_ = respawn
	// Rust #66474: start the child running, then attach containment opportunistically.
	// A crash between spawn and resume can no longer strand a suspended git process.
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		job = 0
	}
	if job != 0 {
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
				LimitFlags: jobObjectLimitKillOnJobClose,
			},
		}
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			windows.CloseHandle(job)
			job = 0
		}
	}
	// Keep any flags the caller already selected (Go assigns creation flags
	// directly, where Rust's `creation_flags` replaces them) and suppress the
	// console window: a detached app-server owns no console, so `git` would
	// otherwise pop a terminal window per invocation (Rust #48483).
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &windows.SysProcAttr{}
	}
	envutil.SuppressConsoleWindow(cmd)
	if err := cmd.Start(); err != nil {
		if job != 0 {
			windows.CloseHandle(job)
		}
		return nil, err
	}
	if job == 0 {
		return &gitProcessTree{cmd: cmd}, nil
	}
	processHandle, err := openGitProcessHandle(cmd.Process.Pid)
	if err != nil {
		windows.CloseHandle(job)
		return &gitProcessTree{cmd: cmd}, nil
	}
	defer windows.CloseHandle(processHandle)
	if err := assignGitProcessToJob(job, processHandle); err != nil {
		windows.CloseHandle(job)
		return &gitProcessTree{cmd: cmd}, nil
	}
	return &gitProcessTree{cmd: cmd, job: job}, nil
}

func openGitProcessHandle(pid int) (windows.Handle, error) {
	handle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		uint32(pid),
	)
	if err != nil {
		return 0, fmt.Errorf("open git process: %w", err)
	}
	return handle, nil
}

func (t *gitProcessTree) wait() error {
	if t == nil {
		return nil
	}
	err := t.cmd.Wait()
	if t.job != 0 {
		windows.CloseHandle(t.job)
		t.job = 0
	}
	return err
}

func (t *gitProcessTree) kill() {
	if t == nil {
		return
	}
	if t.job != 0 {
		_ = windows.TerminateJobObject(t.job, 1)
		windows.CloseHandle(t.job)
		t.job = 0
		return
	}
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
}
