// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build unix

package agent

import (
	"os/exec"
	"syscall"
)

// ownGroup runs cmd in its own process group and kills the whole group on
// cancel, so a cancelled build stops its package manager's children too.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
