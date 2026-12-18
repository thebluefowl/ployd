// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package relnotes

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Field and record separators for git log's output: they cannot appear
// in a commit message typed by hand.
const (
	fieldSep  = "\x1f"
	recordSep = "\x1e"
)

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: always git; refs come from the release workflow
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// PreviousTag is the newest v* tag reachable from to's parent, i.e. the
// release before the one at to; empty when there is none.
func PreviousTag(ctx context.Context, dir, to string) (string, error) {
	if _, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", to+"^"); err != nil {
		return "", nil // to is the first commit
	}
	tags, err := git(ctx, dir, "tag", "--merged", to+"^", "--list", "v[0-9]*")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(tags) == "" {
		return "", nil
	}
	// The nearest tag by history, not the highest version.
	out, err := git(ctx, dir, "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*", to+"^")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Log lists the commits after from up to to, newest first, without merge
// commits; with from empty, every commit reachable from to.
func Log(ctx context.Context, dir, from, to string) ([]Commit, error) {
	rng := to
	if from != "" {
		rng = from + ".." + to
	}
	out, err := git(ctx, dir, "log", "--no-merges", "--format=%H"+fieldSep+"%s"+fieldSep+"%b"+recordSep, rng)
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for rec := range strings.SplitSeq(out, recordSep) {
		rec = strings.TrimLeft(rec, "\n")
		if strings.TrimSpace(rec) == "" {
			continue
		}
		f := strings.SplitN(rec, fieldSep, 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("unexpected git log record %q", rec)
		}
		commits = append(commits, Commit{Hash: f[0], Subject: f[1], Body: strings.TrimSpace(f[2])})
	}
	return commits, nil
}

// CommitDate is to's committer date as YYYY-MM-DD (UTC), so the notes of
// one tag are the same whenever they are written.
func CommitDate(ctx context.Context, dir, to string) (string, error) {
	out, err := git(ctx, dir, "log", "-1", "--format=%cd", "--date=format-local:%Y-%m-%d", to)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}
