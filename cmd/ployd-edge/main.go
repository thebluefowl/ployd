// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-edge (or `ployd-edge serve`) runs the edge; `ployd-edge gc`
// sweeps unreferenced blobs (run it from a single CronJob only). It takes
// the same commands, flags and environment as the Rust ployd-edge it
// replaces.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/thebluefowl/ployd/internal/edgeproxy"
	"github.com/thebluefowl/ployd/internal/version"
)

const usage = `usage: ployd-edge [serve]
       ployd-edge gc [--dry-run] [--grace-hours N]
       ployd-edge --version

Configuration is read from the environment: PLOYD_EDGE_ADDR, PLOYD_EDGE_METRICS_ADDR,
PLOYD_API_GRPC, PLOYD_EDGE_TOKEN, PLOYD_EDGE_STATE_DIR, PLOYD_S3_ENDPOINT, PLOYD_S3_BUCKET,
PLOYD_S3_REGION, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, PLOYD_EDGE_MEMORY_CACHE_MB,
PLOYD_EDGE_DISK_CACHE_MB, PLOYD_EDGE_CLUSTER_CIDRS, PLOYD_EDGE_EGRESS_ALLOW_HOSTS,
PLOYD_EDGE_GEOIP_DB, PLOYD_EDGE_WAKE_QUEUE.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "ployd-edge: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "serve":
		cfg, err := edgeproxy.ConfigFromEnv()
		if err != nil {
			return err
		}
		return edgeproxy.Run(ctx, cfg)
	case "gc":
		return runGC(ctx, args[1:], stdout)
	case "--version", "version":
		_, _ = fmt.Fprintf(stdout, "ployd-edge %s\n", version.Version)
		return nil
	case "-h", "--help", "help":
		_, _ = fmt.Fprintln(stdout, usage)
		return nil
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, usage)
}

func runGC(ctx context.Context, args []string, stdout io.Writer) error {
	opts := edgeproxy.DefaultGCOptions()
	for len(args) > 0 {
		flag := args[0]
		args = args[1:]
		switch flag {
		case "--dry-run":
			opts.DryRun = true
		case "--grace-hours":
			if len(args) == 0 {
				return errors.New("--grace-hours needs a value")
			}
			v := args[0]
			args = args[1:]
			h, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				return fmt.Errorf("invalid digit found in string: %q", v)
			}
			opts.Grace = time.Duration(h) * time.Hour
		default:
			return fmt.Errorf("unknown gc flag %q\n%s", flag, usage)
		}
	}
	cfg, err := edgeproxy.ConfigFromEnv()
	if err != nil {
		return err
	}
	report, err := edgeproxy.RunGC(ctx, cfg.Store(), opts)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(report)
}
