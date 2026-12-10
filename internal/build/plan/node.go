// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// NodeLines are the Node.js major lines Ployd builds with: the LTS lines
// (main.md, "Node version selection"). Order: oldest first.
var NodeLines = []string{"22", "24", "26"}

// nodeEOL is each line's end of life (the Node.js release schedule).
// Lines not listed (odd, or older than 22) are past it.
var nodeEOL = map[int]time.Time{
	18: time.Date(2025, 4, 30, 0, 0, 0, 0, time.UTC),
	20: time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC),
	22: time.Date(2027, 4, 30, 0, 0, 0, 0, time.UTC),
	24: time.Date(2028, 4, 30, 0, 0, 0, 0, time.UTC),
	26: time.Date(2029, 4, 30, 0, 0, 0, 0, time.UTC),
}

// eolSoon is how long before its end of life a line gets a warning.
const eolSoon = 180 * 24 * time.Hour

// ltsCodenames are the `lts/<name>` aliases .nvmrc may use.
var ltsCodenames = map[string]int{"hydrogen": 18, "iron": 20, "jod": 22, "krypton": 24}

// NodeRequest is what named the Node.js version and what it said.
type NodeRequest struct {
	// Source is "ployd.toml", "project", "engines", ".nvmrc",
	// ".node-version" or "default".
	Source string `json:"source"`
	// Value is the text as written ("^20.11", "lts/*", ...).
	Value string `json:"value,omitempty"`
}

// selectNode picks the build's Node.js line in this order: ployd.toml
// [build] node, the project setting, package.json engines.node, then
// .nvmrc / .node-version, else DefaultNode. A request is a range; the
// newest supported line that satisfies it wins. A request no supported
// line satisfies (an end-of-life line) builds on the oldest supported
// line above it, else the newest; NodeNotes says so in the build log.
func selectNode(files Files, toml, project, engines string, dirs ...string) (string, NodeRequest) {
	reqs := []NodeRequest{{"ployd.toml", toml}, {"project", project}, {"engines", engines}}
	for _, d := range dirs {
		for _, f := range []string{".nvmrc", ".node-version"} {
			if b, err := files.Read(join(d, f)); err == nil {
				reqs = append(reqs, NodeRequest{f, strings.TrimSpace(firstLine(string(b)))})
			}
		}
	}
	for _, r := range reqs {
		if strings.TrimSpace(r.Value) == "" {
			continue
		}
		if line := pickLine(r.Value); line != "" {
			return line, r
		}
	}
	return DefaultNode, NodeRequest{Source: "default"}
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

// pickLine maps a version request to a supported line ("" when the
// request is not a version at all).
func pickLine(req string) string {
	ok, wanted := satisfying(req)
	if wanted == nil {
		return ""
	}
	if ok[DefaultNode] {
		return DefaultNode
	}
	for i := len(NodeLines) - 1; i >= 0; i-- {
		if ok[NodeLines[i]] {
			return NodeLines[i]
		}
	}
	// Nothing supported satisfies it: the oldest supported line above the
	// highest major it names, else the newest supported line.
	hi := 0
	for _, m := range wanted {
		hi = max(hi, m)
	}
	for _, l := range NodeLines {
		if n, _ := strconv.Atoi(l); n >= hi {
			return l
		}
	}
	return NodeLines[len(NodeLines)-1]
}

var (
	cmpRe   = regexp.MustCompile(`^(>=|<=|>|<|=|\^|~)?\s*v?(\d+)(?:\.(\d+|x|\*))?(?:\.(\d+|x|\*))?`)
	hyphRe  = regexp.MustCompile(`^v?(\d+)\S*\s+-\s+v?(\d+)`)
	digitRe = regexp.MustCompile(`\d+`)
)

// satisfying evaluates a semver range at the granularity of major lines:
// which supported lines it allows, and the majors it names (nil when the
// text is not a version request).
func satisfying(req string) (map[string]bool, []int) {
	req = strings.ToLower(strings.TrimSpace(req))
	ok := map[string]bool{}
	switch {
	case req == "node" || req == "latest" || req == "current" || req == "*" || req == "x" ||
		req == "lts/*" || req == "lts" || req == "stable":
		for _, l := range NodeLines {
			ok[l] = true
		}
		return ok, []int{}
	case strings.HasPrefix(req, "lts/"):
		n, known := ltsCodenames[strings.TrimPrefix(req, "lts/")]
		if !known {
			return nil, nil
		}
		req = strconv.Itoa(n)
	}
	var named []int
	for _, alt := range strings.Split(req, "||") {
		alt = strings.TrimSpace(alt)
		if m := hyphRe.FindStringSubmatch(alt); m != nil {
			lo, _ := strconv.Atoi(m[1])
			hi, _ := strconv.Atoi(m[2])
			named = append(named, lo, hi)
			for _, l := range NodeLines {
				if n, _ := strconv.Atoi(l); n >= lo && n <= hi {
					ok[l] = true
				}
			}
			continue
		}
		allowed := map[string]bool{}
		for _, l := range NodeLines {
			allowed[l] = true
		}
		parts := strings.Fields(alt)
		seen := false
		for i := 0; i < len(parts); i++ {
			p := parts[i]
			// ">= 20" written with a space.
			if (p == ">=" || p == "<=" || p == ">" || p == "<" || p == "=" || p == "^" || p == "~") && i+1 < len(parts) {
				p += parts[i+1]
				i++
			}
			m := cmpRe.FindStringSubmatch(p)
			if m == nil {
				continue
			}
			seen = true
			maj, _ := strconv.Atoi(m[2])
			named = append(named, maj)
			minorSet := m[3] != "" && m[3] != "x" && m[3] != "*" && m[3] != "0"
			for _, l := range NodeLines {
				n, _ := strconv.Atoi(l)
				var pass bool
				switch m[1] {
				case ">=":
					pass = n >= maj
				case ">":
					// ">20" is 21 and later; ">20.1" still allows 20.
					pass = n > maj || (n == maj && minorSet)
				case "<":
					pass = n < maj || (n == maj && minorSet)
				case "<=":
					pass = n <= maj
				default: // "", "=", "^", "~"
					pass = n == maj
				}
				if !pass {
					allowed[l] = false
				}
			}
		}
		if !seen {
			continue
		}
		for l, v := range allowed {
			if v {
				ok[l] = true
			}
		}
	}
	if named == nil {
		if digitRe.MatchString(req) {
			return ok, []int{}
		}
		return nil, nil
	}
	return ok, named
}

// NodeNotes are the build log's warnings about the Node.js line: a request
// that named an end-of-life line, and a line at or near its end of life.
func NodeNotes(p Plan, now time.Time) []string {
	var out []string
	r := p.NodeRequest
	if r.Value != "" {
		_, named := satisfying(r.Value)
		for _, m := range named {
			if strconv.Itoa(m) == p.Node {
				continue
			}
			if eol, known := nodeEOL[m]; (known && !now.Before(eol)) || (!known && m < 22) {
				out = append(out, fmt.Sprintf("Node.js %d (%s %q) has reached end of life; building with Node.js %s",
					m, r.Source, r.Value, p.Node))
				break
			}
			if !supported(strconv.Itoa(m)) {
				out = append(out, fmt.Sprintf("Node.js %d (%s %q) is not a supported line (%s); building with Node.js %s",
					m, r.Source, r.Value, strings.Join(NodeLines, ", "), p.Node))
				break
			}
		}
	}
	if n, err := strconv.Atoi(p.Node); err == nil {
		if eol, known := nodeEOL[n]; known {
			switch {
			case !now.Before(eol):
				out = append(out, fmt.Sprintf("Node.js %d reached end of life on %s; move to a newer line", n, eol.Format("2006-01-02")))
			case eol.Sub(now) <= eolSoon:
				out = append(out, fmt.Sprintf("Node.js %d reaches end of life on %s; plan the move to a newer line", n, eol.Format("2006-01-02")))
			}
		}
	}
	return out
}

func supported(l string) bool {
	for _, s := range NodeLines {
		if s == l {
			return true
		}
	}
	return false
}
