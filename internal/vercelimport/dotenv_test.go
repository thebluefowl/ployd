// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package vercelimport_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/vercelimport"
)

func TestParseDotenv(t *testing.T) {
	src := "\ufeff# comment\n\nA=1\nexport B = two words # trailing\nC=\"line\\nbreak \\\"q\\\" \\\\ # kept\" # c\n" +
		"D='raw \\n $X'\nE=\nA=3\nF=a#b\n"
	got, err := vercelimport.ParseDotenv(src)
	if err != nil {
		t.Fatal(err)
	}
	want := []vercelimport.Pair{{"A", "3"}, {"B", "two words"}, {"C", "line\nbreak \"q\" \\ # kept"},
		{"D", `raw \n $X`}, {"E", ""}, {"F", "a#b"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestParseDotenvErrorsNameTheLineNotTheValue(t *testing.T) {
	for src, line := range map[string]string{
		"A=1\nnot a pair\n":  "line 2",
		"1A=x\n":             "line 1",
		"A=\"open\n":         "line 1",
		"A=\"x\" junk\n":     "line 1",
		"\n\nSECRET-KEY=v\n": "line 3",
	} {
		_, err := vercelimport.ParseDotenv(src)
		if err == nil || !strings.Contains(err.Error(), line) {
			t.Errorf("%q: %v, want %s", src, err, line)
		} else if strings.Contains(err.Error(), "junk") || strings.Contains(err.Error(), "open") {
			t.Errorf("error leaks content: %v", err)
		}
	}
}

func TestDropSystem(t *testing.T) {
	kept, warnings := vercelimport.DropSystem([]vercelimport.Pair{{"VERCEL_URL", "x"}, {"VERCEL", "1"}, {"DB", "s3cret"}, {"NEXT_PUBLIC_X", "y"}})
	if len(kept) != 2 || kept[0].Key != "DB" || len(warnings) != 2 {
		t.Errorf("%v %v", kept, warnings)
	}
	for _, w := range warnings {
		if strings.Contains(w, "s3cret") || strings.Contains(w, "x\"") {
			t.Errorf("warning leaks a value: %q", w)
		}
	}
}
