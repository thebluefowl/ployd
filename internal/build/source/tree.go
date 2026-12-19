// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package source

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"sort"
	"strings"
)

// workspaceFiles are the repo-root files that shape a workspace install;
// they count towards the tree of a project in a subdirectory.
var workspaceFiles = []string{
	"package.json", "package-lock.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", "yarn.lock",
	".yarnrc.yml", "bun.lock", "bun.lockb", ".npmrc", ".nvmrc", ".node-version",
}

// TreeHash is the build key's "tree" input: a content hash of every file
// under root plus, for a project in a subdirectory, the workspace packages
// it depends on (followed transitively through package.json dependencies
// that name another package in the repo) and the repo-root workspace files.
// It also returns the directories it covered, for the build log.
//
// The tarball source has no git tree ids, so this hashes contents: path,
// file kind (regular, executable, symlink) and SHA-256, sorted by path.
//
// watch are extra repo-root globs (ployd.toml [build] watch) whose files
// count too. A glob also covers everything below a directory it matches.
// shortcut: path.Match syntax, so no "**" in the middle; upgrade if asked.
func (s *Snapshot) TreeHash(root string, watch ...string) (string, []string) {
	root = cleanDir(root)
	dirs := s.workspaceDeps(root)
	h := sha256.New()
	paths := s.Paths()
	sort.Strings(paths)
	extra := map[string]bool{}
	if root != "." {
		for _, f := range workspaceFiles {
			extra[f] = true
		}
	}
	for _, p := range paths {
		if !extra[p] && !underAny(p, dirs) && !watched(p, watch) {
			continue
		}
		e := s.files[p]
		h.Write([]byte(p))
		h.Write([]byte{0})
		h.Write([]byte(e.mode))
		h.Write([]byte{0})
		h.Write([]byte(e.digest))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), dirs
}

// watched reports whether p, or a directory above it, matches a glob.
func watched(p string, globs []string) bool {
	for _, g := range globs {
		g = strings.TrimSuffix(strings.TrimPrefix(g, "/"), "/**")
		for q := p; q != "." && q != "/"; q = path.Dir(q) {
			if ok, _ := path.Match(g, q); ok {
				return true
			}
		}
	}
	return false
}

func cleanDir(d string) string {
	d = path.Clean(strings.TrimPrefix(d, "/"))
	if d == "" || d == "/" {
		return "."
	}
	return d
}

func underAny(p string, dirs []string) bool {
	for _, d := range dirs {
		if d == "." || p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

type pkgJSON struct {
	Name                 string            `json:"name"`
	Dependencies         map[string]string `json:"dependencies"`
	DevDependencies      map[string]string `json:"devDependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
}

// workspaceDeps returns root and the directories of the in-repo packages it
// depends on, sorted.
func (s *Snapshot) workspaceDeps(root string) []string {
	if root == "." {
		return []string{"."}
	}
	byName := map[string]string{}
	pkgs := map[string]pkgJSON{}
	for p, b := range s.kept {
		if path.Base(p) != "package.json" || strings.Contains(p, "node_modules/") {
			continue
		}
		var pj pkgJSON
		if json.Unmarshal(b, &pj) != nil {
			continue
		}
		dir := path.Dir(p)
		pkgs[dir] = pj
		if pj.Name != "" {
			if _, dup := byName[pj.Name]; !dup {
				byName[pj.Name] = dir
			}
		}
	}
	seen := map[string]bool{root: true}
	queue := []string{root}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		pj := pkgs[d]
		for _, deps := range []map[string]string{pj.Dependencies, pj.DevDependencies, pj.OptionalDependencies, pj.PeerDependencies} {
			for name := range deps {
				if dep, ok := byName[name]; ok && !seen[dep] && dep != "." {
					seen[dep] = true
					queue = append(queue, dep)
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for d := range seen {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}
