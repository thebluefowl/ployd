// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-relnotes writes a release's notes from the conventional
// commits since the previous v* tag (WP-34):
//
//	go run ./cmd/ployd-relnotes -version v0.4.0 -to v0.4.0 \
//	  -repo https://github.com/acme/ployd > notes.md
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/thebluefowl/ployd/internal/relnotes"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ployd-relnotes:", err)
		os.Exit(1)
	}
}

func run() error {
	version := flag.String("version", "", "the release's version, e.g. v0.4.0 (required)")
	to := flag.String("to", "HEAD", "the commit or tag being released")
	from := flag.String("from", "", "the previous release's tag (default: the nearest v* tag before -to)")
	repo := flag.String("repo", "", "repository URL for links, e.g. https://github.com/acme/ployd")
	dir := flag.String("C", ".", "the git repository")
	flag.Parse()
	if *version == "" {
		return fmt.Errorf("-version is required")
	}
	ctx := context.Background()
	prev := *from
	if prev == "" {
		var err error
		if prev, err = relnotes.PreviousTag(ctx, *dir, *to); err != nil {
			return err
		}
	}
	commits, err := relnotes.Log(ctx, *dir, prev, *to)
	if err != nil {
		return err
	}
	date, err := relnotes.CommitDate(ctx, *dir, *to)
	if err != nil {
		return err
	}
	_, err = fmt.Print(relnotes.Render(relnotes.Release{
		Version: *version, Previous: prev, Date: date, RepoURL: *repo,
	}, commits))
	return err
}
