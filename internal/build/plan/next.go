// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"encoding/json"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Next.js (WP-15). `output: 'export'` is a static site (an SPA served by
// ployd-edge from out/); anything else is a standalone node-server: the
// build pod forces `output: 'standalone'` for the build only (a wrapper
// next.config written into the pod's copy of the source, never committed),
// builds the image from .next/standalone, and uploads _next/static and
// public/ with ployd-sync so ployd-edge serves them (agent, image.Next).

// Builders of a node-server image.
const (
	// BuilderRailpack is the default: a Railpack plan built by BuildKit.
	BuilderRailpack = "railpack"
	// BuilderNextStandalone builds Next.js with a Dockerfile (image.Next):
	// next build in BuildKit, .next/standalone on a slim Node image, the
	// static assets exported for ployd-sync.
	BuilderNextStandalone = "next-standalone"
)

// NextConfigFiles are the names Next.js loads its config from, in its
// own order of preference.
var NextConfigFiles = []string{"next.config.js", "next.config.mjs", "next.config.ts", "next.config.mts", "next.config.cjs"}

// Next is what the plan knows about a Next.js app.
type Next struct {
	// ConfigFile is the app's next.config file name ("" when none).
	ConfigFile string `json:"configFile,omitempty"`
	// Standalone is true when the config already says output: 'standalone'
	// (then it is used as it is; otherwise the build wraps it).
	Standalone bool `json:"standalone"`
	// Export is true for `output: 'export'` (a static site).
	Export bool `json:"export"`
	// ModuleType is package.json "type" ("module" or ""), for the wrapper.
	ModuleType string `json:"moduleType,omitempty"`
}

var (
	outputExportRe     = regexp.MustCompile("output\\s*:\\s*[\"'`]export[\"'`]")
	outputStandaloneRe = regexp.MustCompile("output\\s*:\\s*[\"'`]standalone[\"'`]")
	maxDurationRe      = regexp.MustCompile(`export\s+const\s+maxDuration\s*(?::\s*number\s*)?=\s*(\d+)`)
)

func readNext(files Files, root string, pkg packageJSON) *Next {
	n := &Next{}
	if pkg.Type == "module" {
		n.ModuleType = "module"
	}
	for _, f := range NextConfigFiles {
		b, err := files.Read(join(root, f))
		if err != nil {
			if files.Has(join(root, f)) && n.ConfigFile == "" {
				n.ConfigFile = f
			}
			continue
		}
		n.ConfigFile = f
		src := stripComments(string(b))
		n.Export = outputExportRe.MatchString(src)
		n.Standalone = outputStandaloneRe.MatchString(src)
		break
	}
	return n
}

var (
	blockCommentRe = regexp.MustCompile(`(?s)/\*.*?\*/`)
	lineCommentRe  = regexp.MustCompile(`(?m)^\s*//.*$`)
)

func stripComments(s string) string {
	return lineCommentRe.ReplaceAllString(blockCommentRe.ReplaceAllString(s, ""), "")
}

// Lister is a Files that can list its paths (source.Snapshot, Dir).
type Lister interface {
	Paths() []string
}

// Paths lists the regular files under the directory (repo-relative,
// "/"-separated), skipping node_modules, .git and build output.
func (d Dir) Paths() []string {
	var out []string
	_ = filepath.WalkDir(string(d), func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an unreadable entry is skipped
		}
		if e.IsDir() {
			switch e.Name() {
			case "node_modules", ".git", ".next":
				return filepath.SkipDir
			}
			return nil
		}
		if rel, err := filepath.Rel(string(d), p); err == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// MaxDuration is the largest `export const maxDuration = N` (seconds) in
// the app's route segment files (App Router route, page and layout
// files, Pages Router API routes) and vercel.json `functions`, 0 when none
// says. It sets the gateway's route timeout when ployd.toml [server]
// route_timeout does not.
func MaxDuration(files Files, root string) int {
	best := 0
	if l, ok := files.(Lister); ok {
		prefix := ""
		if root != "." {
			prefix = root + "/"
		}
		for _, p := range l.Paths() {
			if !strings.HasPrefix(p, prefix) || strings.Contains(p, "node_modules/") || !segmentFile(strings.TrimPrefix(p, prefix)) {
				continue
			}
			b, err := files.Read(p)
			if err != nil {
				continue
			}
			for _, m := range maxDurationRe.FindAllStringSubmatch(stripComments(string(b)), -1) {
				if n, err := strconv.Atoi(m[1]); err == nil {
					best = max(best, n)
				}
			}
		}
	}
	if b, err := files.Read(join(root, "vercel.json")); err == nil {
		var v struct {
			Functions map[string]struct {
				MaxDuration int `json:"maxDuration"`
			} `json:"functions"`
		}
		if json.Unmarshal(b, &v) == nil {
			for _, f := range v.Functions {
				best = max(best, f.MaxDuration)
			}
		}
	}
	return best
}

// segmentFile reports whether rel (relative to the app root) is a file
// that may carry route segment config.
func segmentFile(rel string) bool {
	base := path.Base(rel)
	ext := path.Ext(base)
	switch ext {
	case ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".jsx", ".tsx":
	default:
		return false
	}
	name := strings.TrimSuffix(base, ext)
	inApp := strings.HasPrefix(rel, "app/") || strings.HasPrefix(rel, "src/app/")
	if inApp && (name == "route" || name == "page" || name == "layout") {
		return true
	}
	return strings.HasPrefix(rel, "pages/api/") || strings.HasPrefix(rel, "src/pages/api/")
}
