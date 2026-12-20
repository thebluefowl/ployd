// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd is the developer CLI: login, deploy, logs, env, jobs run,
// rollback and import vercel (WP-27).
package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/cli"
	"github.com/thebluefowl/ployd/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	dir, _ := os.Getwd()
	cfg, _ := os.UserConfigDir()
	os.Exit(cli.Run(ctx, os.Args[1:], cli.Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		Getenv: os.Getenv, ConfigDir: cfg, Dir: dir,
		GitRemote: func() string {
			out, _ := exec.CommandContext(ctx, "git", "remote", "get-url", "origin").Output()
			return strings.TrimSpace(string(out))
		},
		PollInterval: 2 * time.Second,
		Version:      version.String(),
		ReadSecret:   cli.ReadSecretFromTerminal,
	}))
}
