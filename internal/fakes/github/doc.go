// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package github is an in-memory fake of the parts of GitHub that Ployd
// talks to: a GitHub App with installations, installation access tokens,
// repositories with per-user permissions, commit statuses, check runs, and
// signed webhook deliveries (push, pull_request including fork PRs, and
// installation events). It also holds repository content (commits and
// branch heads, served as GitHub-style tarballs), signs users in through
// the OAuth web flow (auto-approved) with their organisations, and, with
// Options.Control, offers /__fake/* endpoints to commit and push from
// outside the process (cmd/fake-github, the kind e2e suite).
//
// It is meant for tests in other packages (WP-03 API, WP-12 previews, WP-26
// Vercel import) and for the kind e2e suite, so they never call github.com.
// The REST endpoints follow GitHub's paths and JSON shapes closely enough for
// github.com/google/go-github to be pointed at Server.URL, and webhook bodies
// are marshalled from go-github's own event types.
//
// Usage:
//
//	gh := github.New(github.Options{WebhookURL: receiver.URL, WebhookSecret: "s3cret"})
//	defer gh.Close()
//	repo := gh.AddRepo("acme", "web")
//	inst := gh.AddInstallation("acme", repo)
//	d, err := gh.SendPush(ctx, github.Push{Repo: repo, Ref: "refs/heads/main"})
package github
