// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package source gets a build's source: the GitHub tarball of the exact
// commit, fetched with a short-lived installation token. The scheduler
// reads it to compute the build key (Snapshot); the in-pod driver extracts
// it (Extract).
//
// A git mirror per repo with a blobless fetch by SHA is the planned
// optimisation (build.md "Fast checkout"); it fits behind Fetcher.
package source

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits on a source tarball, so a hostile repo cannot fill the disk.
const (
	MaxFiles      = 200_000
	MaxTotalBytes = 4 << 30
	// MaxKeptTotal is the most content a Snapshot keeps in memory, in all.
	MaxKeptTotal = 32 << 20
	// MaxKeptFile is the largest file a Snapshot keeps the content of.
	MaxKeptFile = 1 << 20
)

// ErrTooLarge means the tarball is over MaxFiles or MaxTotalBytes.
var ErrTooLarge = errors.New("source: tarball too large")

// keptNames are files a Snapshot keeps the content of (plan detection and
// the workspace graph read them); every file gets a content hash.
var keptNames = map[string]bool{
	"package.json": true, "ployd.toml": true, "pnpm-workspace.yaml": true, "vercel.json": true,
	".nvmrc": true, ".node-version": true, ".yarnrc.yml": true,
}

// keptPrefixes are file name prefixes whose content is kept when small
// (WP-15): Next.js config and the route segment files whose maxDuration
// sets the gateway timeout.
var keptPrefixes = []string{"next.config.", "route.", "page.", "layout."}

// keptBundleExts are the extensions of files a manifests or helm project
// renders (WP-29: YAML, Kustomize and chart files, values, generator
// inputs). They are kept when small and while the budget lasts; a render
// that misses one says so.
var keptBundleExts = map[string]bool{
	".yaml": true, ".yml": true, ".json": true, ".tpl": true, ".txt": true, ".env": true,
	".properties": true, ".conf": true, ".cfg": true, ".ini": true, ".toml": true,
}

// maxKeptBundleFile is the largest such file kept.
const maxKeptBundleFile = 256 << 10

func keptBundle(name string, size int64) bool {
	return size <= maxKeptBundleFile && keptBundleExts[path.Ext(name)] && !strings.Contains("/"+name, "/node_modules/")
}

// maxKeptSource is the largest source file kept for a maxDuration scan.
const maxKeptSource = 256 << 10

func kept(name string, size int64) bool {
	base := path.Base(name)
	if keptNames[base] {
		return size <= MaxKeptFile
	}
	if size > maxKeptSource || strings.Contains(name, "node_modules/") {
		return false
	}
	switch path.Ext(base) {
	case ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".jsx", ".tsx":
	default:
		return false
	}
	for _, p := range keptPrefixes {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	// Pages Router API routes may export maxDuration too.
	return strings.HasPrefix(name, "pages/api/") || strings.Contains(name, "/pages/api/") ||
		strings.HasPrefix(name, "src/pages/api/")
}

// entry is one file of the tree.
type entry struct {
	mode   string // "f" regular, "x" executable, "l" symlink
	digest string
}

// walk reads a GitHub tarball (gzip; every path under one top-level
// directory, which is stripped) and calls fn for each regular file and
// symlink with its repo-relative path.
func walk(r io.Reader, fn func(name string, h *tar.Header, body io.Reader) error) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("source: not a gzip tarball: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	var files int
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("source: reading tarball: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name, ok := stripTop(h.Name)
		if !ok {
			continue
		}
		if !local(name) {
			return fmt.Errorf("source: unsafe path %q in tarball", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeSymlink:
		default:
			continue
		}
		files++
		total += h.Size
		if files > MaxFiles || total > MaxTotalBytes {
			return ErrTooLarge
		}
		if err := fn(name, h, tr); err != nil {
			return err
		}
	}
}

// stripTop removes the tarball's top-level directory ("owner-repo-sha/").
func stripTop(name string) (string, bool) {
	name = strings.TrimPrefix(name, "./")
	i := strings.IndexByte(name, '/')
	if i < 0 || i == len(name)-1 {
		return "", false
	}
	return name[i+1:], true
}

func local(name string) bool {
	return filepath.IsLocal(name) && !strings.Contains(name, `\`)
}

// Snapshot is a tarball's file list with a content hash per file and the
// content of the few small files build planning reads.
type Snapshot struct {
	files map[string]entry
	kept  map[string][]byte
}

// ReadSnapshot reads a gzip tarball into a Snapshot.
func ReadSnapshot(r io.Reader) (*Snapshot, error) {
	s := &Snapshot{files: map[string]entry{}, kept: map[string][]byte{}}
	var keptTotal int64
	err := walk(r, func(name string, h *tar.Header, body io.Reader) error {
		if h.Typeflag == tar.TypeSymlink {
			sum := sha256.Sum256([]byte(h.Linkname))
			s.files[name] = entry{mode: "l", digest: hex.EncodeToString(sum[:])}
			return nil
		}
		hh := sha256.New()
		var keep []byte
		if keptBundle(name, h.Size) && !kept(name, h.Size) && keptTotal+h.Size <= MaxKeptTotal {
			keptTotal += h.Size
			b, err := io.ReadAll(io.TeeReader(body, hh))
			if err != nil {
				return err
			}
			keep = b
		} else if kept(name, h.Size) {
			if keptTotal += h.Size; keptTotal > MaxKeptTotal {
				return ErrTooLarge
			}
			b, err := io.ReadAll(io.TeeReader(body, hh))
			if err != nil {
				return err
			}
			keep = b
		} else if _, err := io.Copy(hh, body); err != nil {
			return err
		}
		mode := "f"
		if h.Mode&0o111 != 0 {
			mode = "x"
		}
		s.files[name] = entry{mode: mode, digest: hex.EncodeToString(hh.Sum(nil))}
		if keep != nil {
			s.kept[name] = keep
		}
		return nil
	})
	return s, err
}

// Has reports whether path (repo-relative, "/"-separated) is in the tree.
func (s *Snapshot) Has(p string) bool { _, ok := s.files[path.Clean(p)]; return ok }

// Read returns a kept file's content.
func (s *Snapshot) Read(p string) ([]byte, error) {
	b, ok := s.kept[path.Clean(p)]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return b, nil
}

// Paths lists every path, unsorted.
func (s *Snapshot) Paths() []string {
	out := make([]string, 0, len(s.files))
	for p := range s.files {
		out = append(out, p)
	}
	return out
}

// Extract writes a gzip tarball under dir (created if missing). Paths that
// would leave dir, through ".." or through a symlink extracted earlier,
// are refused.
//
// dir is 0755 like the directories inside it: it becomes the build
// context, whose modes the image keeps, and the app runs as another user
// (uid 1000) than the build.
func Extract(r io.Reader, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // the build context is read by the app's user
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // the build context is read by the app's user
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return walk(r, func(name string, h *tar.Header, body io.Reader) error {
		if d := path.Dir(name); d != "." {
			if err := root.MkdirAll(d, 0o755); err != nil {
				return fmt.Errorf("source: %s: %w", name, err)
			}
		}
		if h.Typeflag == tar.TypeSymlink {
			// os.Root refuses later writes that go through a symlink out of
			// dir, so a link may point anywhere without escaping.
			return root.Symlink(h.Linkname, name)
		}
		mode := os.FileMode(0o644)
		if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return fmt.Errorf("source: %s: %w", name, err)
		}
		if _, err := io.Copy(f, body); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	})
}
