// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package relnotes writes release notes from conventional commits
// (https://www.conventionalcommits.org): "type(scope)!: description", with
// a "BREAKING CHANGE:" footer for the details of a breaking change. A
// commit that does not follow the convention is still listed, under
// "Other changes", so nothing that shipped is left out.
package relnotes

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Commit is one commit as git log gives it.
type Commit struct {
	Hash    string
	Subject string
	Body    string
}

// Change is a commit read as a conventional commit.
type Change struct {
	Hash string
	// Type is the lower-cased type ("feat", "fix", ...); empty when the
	// subject does not follow the convention.
	Type        string
	Scope       string
	Description string
	Breaking    bool
	// BreakingNote is the text of the BREAKING CHANGE footer, if any.
	BreakingNote string
}

var (
	header = regexp.MustCompile(`^([A-Za-z]+)(?:\(([^()]*)\))?(!)?: +(\S.*)$`)
	footer = regexp.MustCompile(`^BREAKING[ -]CHANGE: *(.*)$`)
	// Another footer ("Token: value" or "Token #value") ends a breaking note.
	otherFooter = regexp.MustCompile(`^[A-Za-z][A-Za-z-]*(?:: | #)`)
	pullRef     = regexp.MustCompile(`\(#([0-9]+)\)`)
)

// Parse reads one commit.
func Parse(c Commit) Change {
	ch := Change{Hash: c.Hash, Description: strings.TrimSpace(c.Subject)}
	if m := header.FindStringSubmatch(ch.Description); m != nil {
		ch.Type = strings.ToLower(m[1])
		ch.Scope = strings.TrimSpace(m[2])
		ch.Breaking = m[3] == "!"
		ch.Description = m[4]
	}
	if note, ok := breakingNote(c.Body); ok {
		ch.Breaking = true
		ch.BreakingNote = note
	}
	return ch
}

// breakingNote finds the BREAKING CHANGE footer; its text runs to the
// next blank line or the next footer.
func breakingNote(body string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	for i, l := range lines {
		m := footer.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		parts := []string{}
		if s := strings.TrimSpace(m[1]); s != "" {
			parts = append(parts, s)
		}
		for _, next := range lines[i+1:] {
			t := strings.TrimSpace(next)
			if t == "" || otherFooter.MatchString(t) {
				break
			}
			parts = append(parts, t)
		}
		return strings.Join(parts, " "), true
	}
	return "", false
}

// A section of the notes and the commit types it holds, in order. A type
// no section names goes under "Other changes".
type section struct {
	title string
	types []string
}

var sections = []section{
	{"Features", []string{"feat"}},
	{"Bug fixes", []string{"fix"}},
	{"Performance", []string{"perf"}},
	{"Security", []string{"security", "sec"}},
	{"Reverts", []string{"revert"}},
	{"Documentation", []string{"docs"}},
	{"Maintenance", []string{"refactor", "build", "ci", "test", "chore", "style", "deps"}},
}

const otherTitle = "Other changes"

// Release describes the notes to write.
type Release struct {
	Version string
	// Previous is the tag the notes start after; empty for the first release.
	Previous string
	// Date is shown beside the version (YYYY-MM-DD); empty leaves it out.
	Date string
	// RepoURL, e.g. https://github.com/acme/ployd, links commits, pull
	// requests and the compare view; empty writes plain text.
	RepoURL string
}

// Render writes the notes as Markdown. Commits keep the order given
// (git log's, newest first) within each section; release-tooling commits
// ("chore(release): ...") are left out.
func Render(r Release, commits []Commit) string {
	var b strings.Builder
	title := "## " + r.Version
	if r.Date != "" {
		title += " (" + r.Date + ")"
	}
	b.WriteString(title + "\n\n")

	repo := strings.TrimSuffix(r.RepoURL, "/")
	switch {
	case r.Previous != "" && repo != "":
		fmt.Fprintf(&b, "Changes since %s ([compare](%s/compare/%s...%s)).\n", r.Previous, repo, r.Previous, r.Version)
	case r.Previous != "":
		fmt.Fprintf(&b, "Changes since %s.\n", r.Previous)
	default:
		b.WriteString("The first release.\n")
	}

	var changes, breaking []Change
	for _, c := range commits {
		ch := Parse(c)
		if ch.Type == "chore" && ch.Scope == "release" {
			continue
		}
		changes = append(changes, ch)
		if ch.Breaking {
			breaking = append(breaking, ch)
		}
	}
	if len(changes) == 0 {
		b.WriteString("\nNo changes.\n")
		return b.String()
	}

	if len(breaking) > 0 {
		b.WriteString("\n### Breaking changes\n\n")
		for _, ch := range breaking {
			line := entry(ch, repo)
			if ch.BreakingNote != "" {
				line += "\n  " + linkPulls(ch.BreakingNote, repo)
			}
			b.WriteString(line + "\n")
		}
	}

	placed := map[string]bool{}
	for _, s := range sections {
		var lines []string
		for _, ch := range changes {
			if slices.Contains(s.types, ch.Type) {
				lines = append(lines, entry(ch, repo))
			}
		}
		for _, t := range s.types {
			placed[t] = true
		}
		writeSection(&b, s.title, lines)
	}
	var other []string
	for _, ch := range changes {
		if !placed[ch.Type] {
			other = append(other, entry(ch, repo))
		}
	}
	writeSection(&b, otherTitle, other)
	return b.String()
}

func writeSection(b *strings.Builder, title string, lines []string) {
	if len(lines) == 0 {
		return
	}
	b.WriteString("\n### " + title + "\n\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
}

func entry(ch Change, repo string) string {
	line := "- "
	if ch.Scope != "" {
		line += "**" + ch.Scope + ":** "
	}
	line += linkPulls(ch.Description, repo)
	if ch.Hash != "" {
		short := ch.Hash
		if len(short) > 7 {
			short = short[:7]
		}
		if repo != "" {
			line += fmt.Sprintf(" ([%s](%s/commit/%s))", short, repo, ch.Hash)
		} else {
			line += " (" + short + ")"
		}
	}
	return line
}

// linkPulls turns a squash merge's "(#12)" into a link to the pull request.
func linkPulls(s, repo string) string {
	if repo == "" {
		return s
	}
	return pullRef.ReplaceAllString(s, "([#$1]("+repo+"/pull/$1))")
}
