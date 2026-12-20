// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workflows

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Redacted replaces a secret's value in anything stored or logged.
const Redacted = "•••"

var tmplRE = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)

// refs lists the paths of every {{path}} in v's strings.
func refs(v any) []string {
	var out []string
	walk(v, func(s string) string {
		for _, m := range tmplRE.FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		return s
	})
	return out
}

// walk returns a copy of v with f applied to every string.
func walk(v any, f func(string) string) any {
	switch x := v.(type) {
	case string:
		return f(x)
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = walk(e, f)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = walk(e, f)
		}
		return l
	}
	return v
}

// Resolve returns a copy of v with every {{path}} replaced from scope
// (keys trigger, steps, secrets). A string that is exactly one template
// becomes the value itself, whatever its type; a template inside longer
// text is written as text (JSON for objects and lists). A path that
// resolves to nothing is an error.
func Resolve(v any, scope map[string]any) (any, error) {
	switch x := v.(type) {
	case string:
		if m := tmplRE.FindStringSubmatch(x); m != nil && m[0] == x {
			return lookup(scope, m[1])
		}
		var err error
		out := tmplRE.ReplaceAllStringFunc(x, func(t string) string {
			val, e := lookup(scope, tmplRE.FindStringSubmatch(t)[1])
			if e != nil {
				err = e
				return t
			}
			if str, ok := val.(string); ok {
				return str
			}
			return marshal(val)
		})
		return out, err
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			r, err := Resolve(e, scope)
			if err != nil {
				return nil, err
			}
			m[k] = r
		}
		return m, nil
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			r, err := Resolve(e, scope)
			if err != nil {
				return nil, err
			}
			l[i] = r
		}
		return l, nil
	}
	return v, nil
}

func marshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func lookup(scope map[string]any, path string) (any, error) {
	var cur any = scope
	for _, key := range strings.Split(path, ".") {
		switch x := cur.(type) {
		case map[string]any:
			next, ok := x[key]
			if !ok {
				return nil, fmt.Errorf("template {{%s}}: %q not found", path, key)
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(x) {
				return nil, fmt.Errorf("template {{%s}}: no element %q", path, key)
			}
			cur = x[i]
		default:
			return nil, fmt.Errorf("template {{%s}}: %q is not an object or list", path, key)
		}
	}
	return cur, nil
}

// Redact returns a copy of v with every secret value replaced by Redacted.
func Redact(v any, secrets map[string]string) any {
	return walk(v, func(s string) string { return RedactString(s, secrets) })
}

// RedactString is Redact for one string.
func RedactString(s string, secrets map[string]string) string {
	for _, val := range secrets {
		if val != "" {
			s = strings.ReplaceAll(s, val, Redacted)
		}
	}
	return s
}
