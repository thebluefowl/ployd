// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package vercelimport

import (
	"bufio"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Pair is one environment variable. Values are secrets: never log them.
type Pair struct{ Key, Value string }

var keyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseDotenv reads KEY=VALUE lines strictly: blank lines and # comments are
// skipped, `export ` is allowed, double-quoted values understand \n, \r, \t,
// \" and \\, single-quoted values are literal, an unquoted value ends at
// " #". A later duplicate key wins. Any other line is an error naming its
// number (never its content).
func ParseDotenv(src string) ([]Pair, error) {
	var out []Pair
	idx := map[string]int{}
	sc := bufio.NewScanner(strings.NewReader(src))
	sc.Buffer(make([]byte, 0, 64*1024), 300*1024)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if n == 1 {
			line = strings.TrimPrefix(line, "\ufeff")
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !keyRE.MatchString(key) {
			return nil, fmt.Errorf("line %d is not KEY=VALUE", n)
		}
		val, err := value(strings.TrimSpace(val))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		if i, dup := idx[key]; dup {
			out[i].Value = val
			continue
		}
		idx[key] = len(out)
		out = append(out, Pair{key, val})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("cannot read dotenv: %w", err)
	}
	return out, nil
}

// value reads one value: quoted (then anything after the closing quote must
// be a comment) or bare (ending at " #").
func value(val string) (string, error) {
	if val == "" || (val[0] != '"' && val[0] != '\'') {
		if i := strings.Index(val, " #"); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		return val, nil
	}
	q := val[0]
	var b strings.Builder
	for i := 1; i < len(val); i++ {
		c := val[i]
		switch {
		case c == q:
			rest := strings.TrimSpace(val[i+1:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return "", errors.New("text after the closing quote")
			}
			return b.String(), nil
		case c == '\\' && q == '"' && i+1 < len(val):
			i++
			switch val[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(val[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", errors.New("unterminated quote")
}

// DropSystem removes Vercel's system variables (VERCEL, VERCEL_*, which Vercel
// injects and Ployd does not have) and returns a warning for each.
func DropSystem(in []Pair) (kept []Pair, warnings []string) {
	for _, p := range in {
		if strings.HasPrefix(p.Key, "VERCEL_") || p.Key == "VERCEL" {
			warnings = append(warnings, p.Key+": Vercel system variable, skipped")
			continue
		}
		kept = append(kept, p)
	}
	return kept, warnings
}
