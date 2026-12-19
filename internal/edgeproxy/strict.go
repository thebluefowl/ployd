// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// reader reads one JSON object the way the Rust edge's serde types do: a
// field has exactly the type the contract names (a string is never a
// number, null is never a default), unknown fields are ignored, and a
// missing field is an error only when it is required. The first problem is
// kept and the rest of the reads become no-ops, so a caller checks err once.
type reader struct {
	fields map[string]json.RawMessage
	what   string
	// errp is shared with every reader made from this one, so a problem
	// anywhere below shows in err() of the root.
	errp *error
}

func (r *reader) err() error { return *r.errp }

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// newReader reads raw, which must be a JSON object.
func newReader(raw json.RawMessage, what string) *reader {
	return subReader(raw, what, new(error))
}

func subReader(raw json.RawMessage, what string, errp *error) *reader {
	r := &reader{what: what, errp: errp}
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' {
		r.failWith(fmt.Errorf("%s: expected an object", what))
	} else if err := json.Unmarshal(raw, &r.fields); err != nil {
		r.failWith(fmt.Errorf("%s: %w", what, err))
	}
	return r
}

func (r *reader) failWith(err error) {
	if *r.errp == nil {
		*r.errp = err
	}
}

func (r *reader) fail(name string, err error) { r.failWith(fmt.Errorf("%s.%s: %w", r.what, name, err)) }

// field is the raw value of name; ok is false when it is missing, or null
// and allowNull. A missing required field, or a null that is not allowed,
// fails.
func (r *reader) field(name string, required, allowNull bool) (json.RawMessage, bool) {
	if r.err() != nil {
		return nil, false
	}
	raw, present := r.fields[name]
	switch {
	case !present && required:
		r.fail(name, errors.New("missing"))
		return nil, false
	case !present:
		return nil, false
	case isNull(raw) && allowNull:
		return nil, false
	case isNull(raw):
		r.fail(name, errors.New("null is not allowed"))
		return nil, false
	}
	return raw, true
}

// read decodes name into dst (a pointer to a string, uint, bool, ...).
func read[T any](r *reader, name string, required bool, dst *T) {
	if raw, ok := r.field(name, required, false); ok {
		if err := json.Unmarshal(raw, dst); err != nil {
			r.fail(name, err)
		}
	}
}

// readOpt is read for a Rust Option: null is the same as missing.
func readOpt[T any](r *reader, name string, dst *T) {
	if raw, ok := r.field(name, false, true); ok {
		if err := json.Unmarshal(raw, dst); err != nil {
			r.fail(name, err)
		}
	}
}

// list returns the elements of an array field.
func (r *reader) list(name string, required bool) []json.RawMessage {
	var out []json.RawMessage
	read(r, name, required, &out)
	return out
}

// object returns a reader for an object field, or nil when it is missing
// (or null and allowNull).
func (r *reader) object(name string, required, allowNull bool) *reader {
	raw, ok := r.field(name, required, allowNull)
	if !ok {
		return nil
	}
	return subReader(raw, r.what+"."+name, r.errp)
}

// element returns a reader for one array element.
func (r *reader) element(name string, i int, raw json.RawMessage) *reader {
	return subReader(raw, fmt.Sprintf("%s.%s[%d]", r.what, name, i), r.errp)
}
