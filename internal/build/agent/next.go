// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package agent

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/thebluefowl/ployd/internal/build/image"
	"github.com/thebluefowl/ployd/internal/build/plan"
)

// MaxStaticPaths is how many public/ files the gateway routes to
// ployd-edge one by one: an HTTPRoute rule holds 64 matches and
// /_next/static/ is one of them. Files past it are served by the app
// (the image carries public/ too).
const MaxStaticPaths = 63

// maxStaticPathBytes keeps the result within the 4 KiB termination
// message.
const maxStaticPathBytes = 2800

// gatewayPathRe is what a Gateway API path match accepts.
var gatewayPathRe = regexp.MustCompile(`^/(?:[-A-Za-z0-9/._~!$&'()*+,;=:@]|%[0-9a-fA-F]{2})*$`)

// staticSync is ployd-sync's config for a server's static assets: no SPA
// fallback, and the build-id-hashed _next/static files cached for a year.
func staticSync() map[string]any {
	return map[string]any{
		"fallback": nil,
		"headers": []map[string]any{{"source": "/_next/static/*",
			"headers": map[string]string{"Cache-Control": "public, max-age=31536000, immutable"}}},
	}
}

// buildNext builds a Next.js standalone image (image.BuildKit.BuildNext)
// and uploads its static assets for ployd-edge.
func buildNext(ctx context.Context, c Config, p plan.Plan, src string, b *image.BuildKit, w io.Writer,
	say func(string, ...any), s3Key, s3Secret string) (string, Result, error) {
	appDir := filepath.Join(src, filepath.FromSlash(p.Root))
	wrapped, err := image.PrepareNextConfig(appDir, p.Next)
	if err != nil {
		return "", Result{}, err
	}
	if wrapped != "" {
		say("Building a standalone server: %s sets output: \"standalone\" for this build only", wrapped)
	}
	assets := filepath.Join(c.Workspace, "static")
	b.WorkDir = filepath.Join(c.Workspace, "next-image")
	say("Building the Next.js standalone image (Node.js %s) with BuildKit", p.Node)
	digest, err := b.BuildNext(ctx, p, src, c.ImageRef, assets)
	if err != nil {
		return "", Result{}, err
	}
	paths, err := StaticPaths(assets)
	if err != nil {
		return "", Result{}, err
	}
	say("Uploading _next/static and public/ (%d public files)", len(paths))
	if err := upload(ctx, c, w, assets, staticSync(), s3Key, s3Secret); err != nil {
		return "", Result{}, err
	}
	res := Result{StaticManifest: true, StaticPaths: capPaths(paths)}
	if len(res.StaticPaths) < len(paths) {
		say("%d public files are routed to ployd-edge; the app serves the other %d", len(res.StaticPaths), len(paths)-len(res.StaticPaths))
	}
	return digest, res, nil
}

// StaticPaths lists the public/ files in an exported assets directory by
// URL path (everything but _next/), sorted.
func StaticPaths(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "_next" {
				return filepath.SkipDir
			}
			return nil
		}
		out = append(out, "/"+rel)
		return nil
	})
	if os.IsNotExist(err) {
		return nil, nil
	}
	sort.Strings(out)
	return out, err
}

// capPaths keeps the paths a Gateway can match, up to MaxStaticPaths and
// maxStaticPathBytes, shortest directories first (top-level files such as
// /favicon.ico before deep ones).
func capPaths(paths []string) []string {
	ok := make([]string, 0, len(paths))
	for _, p := range paths {
		if gatewayPathRe.MatchString(p) && !strings.HasPrefix(p, "/_next/") && !strings.HasPrefix(p, "/__ployd") {
			ok = append(ok, p)
		}
	}
	sort.SliceStable(ok, func(i, j int) bool {
		di, dj := strings.Count(ok[i], "/"), strings.Count(ok[j], "/")
		if di != dj {
			return di < dj
		}
		return ok[i] < ok[j]
	})
	var out []string
	n := 0
	for _, p := range ok {
		if len(out) == MaxStaticPaths || n+len(p)+3 > maxStaticPathBytes {
			break
		}
		out = append(out, p)
		n += len(p) + 3
	}
	sort.Strings(out)
	return out
}
