// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build !unix

package agent

import "os/exec"

func ownGroup(*exec.Cmd) {}
