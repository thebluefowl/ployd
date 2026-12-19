// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package relnotes

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		name string
		in   Commit
		want Change
	}{
		{"plain type", Commit{Subject: "feat: command jobs"},
			Change{Type: "feat", Description: "command jobs"}},
		{"scope", Commit{Subject: "fix(edge): keep serving on reconnect"},
			Change{Type: "fix", Scope: "edge", Description: "keep serving on reconnect"}},
		{"bang", Commit{Subject: "feat(api)!: drop v0 tokens"},
			Change{Type: "feat", Scope: "api", Description: "drop v0 tokens", Breaking: true}},
		{"type is lower-cased", Commit{Subject: "Fix: typo"},
			Change{Type: "fix", Description: "typo"}},
		{"footer", Commit{Subject: "refactor: rename flags", Body: "Long text.\n\nBREAKING CHANGE: --foo is now --bar\nand --baz is gone.\nRefs: #12"},
			Change{Type: "refactor", Description: "rename flags", Breaking: true, BreakingNote: "--foo is now --bar and --baz is gone."}},
		{"hyphen footer", Commit{Subject: "fix: x", Body: "BREAKING-CHANGE: y"},
			Change{Type: "fix", Description: "x", Breaking: true, BreakingNote: "y"}},
		{"not conventional", Commit{Subject: "WP-17: custom domains"},
			Change{Description: "WP-17: custom domains"}},
		{"words before the colon", Commit{Subject: "Wave 7 integration: fix e2e"},
			Change{Description: "Wave 7 integration: fix e2e"}},
		{"no space after colon", Commit{Subject: "feat:x"},
			Change{Description: "feat:x"}},
		{"breaking text in the body is not a footer", Commit{Subject: "docs: explain", Body: "this is not a BREAKING CHANGE: really"},
			Change{Type: "docs", Description: "explain"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Parse(c.in); got != c.want {
				t.Fatalf("Parse(%q)\n got %+v\nwant %+v", c.in.Subject, got, c.want)
			}
		})
	}
}

func TestRenderGroupsBySectionAndLinks(t *testing.T) {
	commits := []Commit{
		{Hash: "1111111aaaa", Subject: "feat(jobs): command jobs (#9)"},
		{Hash: "2222222bbbb", Subject: "fix: keep serving on reconnect"},
		{Hash: "3333333cccc", Subject: "WP-23: external databases"},
		{Hash: "4444444dddd", Subject: "feat(api)!: drop v0 tokens", Body: "BREAKING CHANGE: tokens issued before v0.2 stop working"},
		{Hash: "5555555eeee", Subject: "chore(release): v0.4.0"},
		{Hash: "6666666ffff", Subject: "ci: pin actions"},
	}
	got := Render(Release{Version: "v0.4.0", Previous: "v0.3.0", Date: "2026-12-18", RepoURL: "https://github.com/acme/ployd/"}, commits)
	want := `## v0.4.0 (2026-12-18)

Changes since v0.3.0 ([compare](https://github.com/acme/ployd/compare/v0.3.0...v0.4.0)).

### Breaking changes

- **api:** drop v0 tokens ([4444444](https://github.com/acme/ployd/commit/4444444dddd))
  tokens issued before v0.2 stop working

### Features

- **jobs:** command jobs ([#9](https://github.com/acme/ployd/pull/9)) ([1111111](https://github.com/acme/ployd/commit/1111111aaaa))
- **api:** drop v0 tokens ([4444444](https://github.com/acme/ployd/commit/4444444dddd))

### Bug fixes

- keep serving on reconnect ([2222222](https://github.com/acme/ployd/commit/2222222bbbb))

### Maintenance

- pin actions ([6666666](https://github.com/acme/ployd/commit/6666666ffff))

### Other changes

- WP-23: external databases ([3333333](https://github.com/acme/ployd/commit/3333333cccc))
`
	if got != want {
		t.Fatalf("Render:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderWithoutRepoOrPrevious(t *testing.T) {
	got := Render(Release{Version: "v0.1.0"}, []Commit{{Hash: "abcdef0123", Subject: "feat: first (#1)"}})
	for _, s := range []string{"## v0.1.0\n", "The first release.", "- first (#1) (abcdef0)"} {
		if !strings.Contains(got, s) {
			t.Errorf("notes lack %q:\n%s", s, got)
		}
	}
	if empty := Render(Release{Version: "v0.1.1", Previous: "v0.1.0"}, nil); !strings.Contains(empty, "No changes.") {
		t.Errorf("empty release:\n%s", empty)
	}
}

// A real repository: the previous tag is found, merges are skipped and
// the range stops at the previous release.
func TestFromGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
			"GIT_AUTHOR_DATE=2026-12-01T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-01T10:00:00Z",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	n := 0
	commit := func(msg string) {
		n++
		name := "f" + strconv.Itoa(n)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(msg), 0o600); err != nil {
			t.Fatal(err)
		}
		run("add", name)
		run("commit", "-q", "-m", msg)
	}
	ctx := context.Background()

	run("init", "-q", "-b", "main")
	commit("feat: one")
	if prev, err := PreviousTag(ctx, dir, "HEAD"); err != nil || prev != "" {
		t.Fatalf("PreviousTag on the first commit = %q, %v", prev, err)
	}
	commit("fix: two")
	if prev, err := PreviousTag(ctx, dir, "HEAD"); err != nil || prev != "" {
		t.Fatalf("PreviousTag with no tags = %q, %v", prev, err)
	}
	run("tag", "v0.1.0")
	run("tag", "not-a-release")
	run("checkout", "-q", "-b", "topic")
	commit("feat(x): three\n\nBREAKING CHANGE: gone")
	run("checkout", "-q", "main")
	commit("docs: four")
	run("merge", "-q", "--no-ff", "-m", "Merge branch topic", "topic")
	run("tag", "v0.2.0")

	prev, err := PreviousTag(ctx, dir, "v0.2.0")
	if err != nil || prev != "v0.1.0" {
		t.Fatalf("PreviousTag(v0.2.0) = %q, %v; want v0.1.0", prev, err)
	}
	commits, err := Log(ctx, dir, prev, "v0.2.0")
	if err != nil {
		t.Fatal(err)
	}
	var subjects []string
	for _, c := range commits {
		subjects = append(subjects, c.Subject)
		if len(c.Hash) != 40 {
			t.Errorf("hash %q", c.Hash)
		}
	}
	if got := strings.Join(subjects, "|"); got != "docs: four|feat(x): three" && got != "feat(x): three|docs: four" {
		t.Fatalf("Log subjects = %q", got)
	}
	date, err := CommitDate(ctx, dir, "v0.2.0")
	if err != nil || date != "2026-12-01" {
		t.Fatalf("CommitDate = %q, %v", date, err)
	}
	notes := Render(Release{Version: "v0.2.0", Previous: prev, Date: date}, commits)
	for _, s := range []string{"### Breaking changes", "  gone", "### Documentation", "- four"} {
		if !strings.Contains(notes, s) {
			t.Errorf("notes lack %q:\n%s", s, notes)
		}
	}
	if strings.Contains(notes, "- one") || strings.Contains(notes, "Merge") {
		t.Errorf("notes include a commit of the previous release or a merge:\n%s", notes)
	}
}
