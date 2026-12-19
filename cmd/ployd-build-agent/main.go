// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-build-agent is the driver inside a build pod: fetch the
// source tarball, detect, install, build, ployd-sync. It is baked into the
// builder image (build/builder.Dockerfile) and configured by environment
// variables and secret files (internal/build/agent). Its output is the
// build log; on failure the reason is also written to the container's
// termination message.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/thebluefowl/ployd/internal/build/agent"
	"github.com/thebluefowl/ployd/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println(version.String())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := agent.FromEnv()
	if err == nil && len(os.Args) > 1 && os.Args[1] == "helper" {
		// The pod's helper container: holds the source token and the
		// object storage keys for the build container (agent.RunHelper).
		if err = agent.RunHelper(ctx, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "helper: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if err == nil {
		err = agent.Run(ctx, cfg)
	}
	if err != nil {
		fmt.Fprintf(os.Stdout, "==> %v\n", err)
		_ = os.WriteFile("/dev/termination-log", []byte(err.Error()), 0o600)
		os.Exit(1)
	}
}
