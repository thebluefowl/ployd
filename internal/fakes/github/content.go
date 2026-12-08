// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha1" //nolint:gosec // commit ids look like git's; not a security use
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	gh "github.com/google/go-github/v93/github"
)

// Repository content: each repository can hold commits (full file trees),
// with branch heads pointing at them. The tarball endpoint serves a commit
// the way GitHub does (a gzip tar with one top-level directory), so a
// builder downloads source from the fake exactly as from GitHub.

// downloadLifetime is how long a tarball redirect URL stays valid
// (codeload's are a few minutes).
const downloadLifetime = 5 * time.Minute

// Commit is a snapshot of a repository's files.
type Commit struct {
	SHA     string
	Parent  string
	Message string
	Time    time.Time
	// Files maps a slash-separated path to its content.
	Files map[string][]byte
}

type download struct {
	repo      string
	sha       string
	expiresAt time.Time
}

// SetFiles makes a commit on branch holding exactly files (replacing the
// tree) and moves the branch head to it. It returns the commit SHA, which
// is derived from the content and the parent, so the same history gives
// the same SHAs.
func (s *Server) SetFiles(r *Repo, branch, message string, files map[string][]byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commitLocked(r, branch, message, copyFiles(files))
}

// Commit changes some files on branch (nil content deletes a path) on top
// of its head and returns the new commit SHA.
func (s *Server) Commit(r *Repo, branch, message string, changes map[string][]byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	head := s.heads[r.FullName()+"#"+branch]
	if head == "" {
		return "", fmt.Errorf("fake github: %s has no branch %q", r.FullName(), branch)
	}
	files := copyFiles(s.commits[r.FullName()+"@"+head].Files)
	for p, b := range changes {
		p = cleanPath(p)
		if b == nil {
			delete(files, p)
			continue
		}
		files[p] = append([]byte(nil), b...)
	}
	return s.commitLocked(r, branch, message, files), nil
}

// SetFS makes a commit on branch from every regular file in fsys.
func (s *Server) SetFS(r *Repo, branch, message string, fsys fs.FS) (string, error) {
	files := map[string][]byte{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		files[p] = b
		return nil
	})
	if err != nil {
		return "", err
	}
	return s.SetFiles(r, branch, message, files), nil
}

// Head is the SHA branch points at, or "" if it has none.
func (s *Server) Head(r *Repo, branch string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heads[r.FullName()+"#"+branch]
}

// CommitAt returns the commit with sha in repo.
func (s *Server) CommitAt(r *Repo, sha string) (Commit, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.commits[r.FullName()+"@"+sha]
	if !ok {
		return Commit{}, false
	}
	out := *c
	out.Files = copyFiles(c.Files)
	return out, true
}

// PushHead sends a push event for branch's current head, as if it had
// just been pushed: before is the head of the previous PushHead for the
// branch (the zero SHA the first time).
func (s *Server) PushHead(ctx context.Context, r *Repo, branch string) (Delivery, error) {
	s.mu.Lock()
	key := r.FullName() + "#" + branch
	head := s.heads[key]
	before := s.pushed[key]
	var msg string
	if c := s.commits[r.FullName()+"@"+head]; c != nil {
		msg = c.Message
	}
	s.mu.Unlock()
	if head == "" {
		return Delivery{}, fmt.Errorf("fake github: %s has no branch %q", r.FullName(), branch)
	}
	d, err := s.SendPush(ctx, Push{Repo: r, Ref: "refs/heads/" + branch, Before: before, After: head, Message: msg})
	if err == nil {
		s.mu.Lock()
		s.pushed[key] = head
		s.mu.Unlock()
	}
	return d, err
}

// commitLocked stores a commit and moves the branch. Caller holds mu.
func (s *Server) commitLocked(r *Repo, branch, message string, files map[string][]byte) string {
	key := r.FullName() + "#" + branch
	parent := s.heads[key]
	if message == "" {
		message = "Update"
	}
	h := sha1.New() //nolint:gosec // see import
	fmt.Fprintf(h, "parent %s\nmessage %s\n", parent, message)
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		fmt.Fprintf(h, "%s %d\n", p, len(files[p]))
		h.Write(files[p])
	}
	sha := hex.EncodeToString(h.Sum(nil))
	s.commits[r.FullName()+"@"+sha] = &Commit{SHA: sha, Parent: parent, Message: message, Time: s.now().UTC(), Files: files}
	s.heads[key] = sha
	return sha
}

// resolve turns a branch name or a (full) SHA into a commit. Caller holds mu.
func (s *Server) resolve(r *Repo, ref string) *Commit {
	ref = strings.TrimPrefix(ref, "refs/heads/")
	if ref == "" {
		ref = r.DefaultBranch
	}
	if sha, ok := s.heads[r.FullName()+"#"+ref]; ok {
		return s.commits[r.FullName()+"@"+sha]
	}
	return s.commits[r.FullName()+"@"+ref]
}

// getTarball answers like GitHub: a 302 to a short-lived download URL.
func (s *Server) getTarball(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	c := s.resolve(repo, r.PathValue("ref"))
	var tok string
	if c != nil {
		tok = randomHex(16)
		s.downloads[tok] = download{repo: repo.FullName(), sha: c.SHA, expiresAt: s.now().Add(downloadLifetime)}
	}
	s.mu.Unlock()
	if c == nil {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	// Absolute, on the host the caller used, so it works both inside the
	// cluster and through a port-forward.
	http.Redirect(w, r, scheme+"://"+r.Host+"/__codeload/"+tok, http.StatusFound)
}

// codeload serves the tarball a getTarball redirect points at. The URL is
// the credential, as with GitHub's codeload links.
func (s *Server) codeload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	d, ok := s.downloads[r.PathValue("token")]
	var c *Commit
	var repo *Repo
	if ok && s.now().Before(d.expiresAt) {
		repo = s.repos[d.repo]
		c = s.commits[d.repo+"@"+d.sha]
	}
	s.mu.Unlock()
	if c == nil || repo == nil {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	prefix := repo.Owner + "-" + repo.Name + "-" + c.SHA[:7] + "/"
	w.Header().Set("Content-Type", "application/x-gzip")
	w.Header().Set("Content-Disposition", "attachment; filename="+strings.TrimSuffix(prefix, "/")+".tar.gz")
	if err := WriteTarball(w, prefix, c); err != nil {
		// Headers are gone; the truncated gzip stream tells the client.
		return
	}
}

// WriteTarball writes c's files as a gzip tar under prefix (GitHub uses
// "<owner>-<repo>-<sha7>/"), with a pax global header holding the commit
// SHA as git archive does.
func WriteTarball(w io.Writer, prefix string, c *Commit) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Typeflag:   tar.TypeXGlobalHeader,
		Name:       "pax_global_header",
		PAXRecords: map[string]string{"comment": c.SHA},
	}); err != nil {
		return err
	}
	dirs := map[string]bool{}
	paths := make([]string, 0, len(c.Files))
	for p := range c.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	writeDir := func(d string) error {
		if dirs[d] {
			return nil
		}
		dirs[d] = true
		return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o775, ModTime: c.Time})
	}
	if err := writeDir(prefix); err != nil {
		return err
	}
	for _, p := range paths {
		// Parent directories first, as git archive writes them.
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			if err := writeDir(prefix + strings.Join(parts[:i], "/") + "/"); err != nil {
				return err
			}
		}
		b := c.Files[p]
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: prefix + p, Mode: 0o664, Size: int64(len(b)), ModTime: c.Time,
		}); err != nil {
			return err
		}
		if _, err := tw.Write(b); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func (s *Server) commitJSON(repo *Repo, c *Commit) *gh.RepositoryCommit {
	when := &gh.Timestamp{Time: c.Time}
	author := &gh.CommitAuthor{Name: new(repo.Owner), Email: new(repo.Owner + "@users.noreply.github.com"), Date: when}
	out := &gh.RepositoryCommit{
		SHA:     new(c.SHA),
		HTMLURL: new(s.URL + "/" + repo.FullName() + "/commit/" + c.SHA),
		Commit: &gh.Commit{
			SHA:       new(c.SHA),
			Message:   new(c.Message),
			Author:    author,
			Committer: author,
		},
	}
	if c.Parent != "" {
		out.Parents = []*gh.Commit{{SHA: new(c.Parent)}}
	}
	return out
}

func (s *Server) getCommit(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.resolve(repo, r.PathValue("ref"))
	if c == nil {
		writeError(w, http.StatusUnprocessableEntity, "No commit found for SHA: "+r.PathValue("ref"))
		return
	}
	writeJSON(w, http.StatusOK, s.commitJSON(repo, c))
}

func (s *Server) getBranch(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := r.PathValue("branch")
	sha, ok := s.heads[repo.FullName()+"#"+name]
	if !ok {
		writeError(w, http.StatusNotFound, "Branch not found")
		return
	}
	writeJSON(w, http.StatusOK, &gh.Branch{
		Name:      new(name),
		Commit:    s.commitJSON(repo, s.commits[repo.FullName()+"@"+sha]),
		Protected: new(false),
	})
}

func copyFiles(in map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(in))
	for p, b := range in {
		out[cleanPath(p)] = append([]byte(nil), b...)
	}
	return out
}

func cleanPath(p string) string {
	return strings.TrimPrefix(path.Clean("/"+p), "/")
}

var errNoRepo = errors.New("fake github: no such repository")
