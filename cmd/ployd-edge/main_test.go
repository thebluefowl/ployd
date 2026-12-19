// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestCommands(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		out     string
		wantErr string
	}{
		{[]string{"--version"}, "ployd-edge ", ""},
		{[]string{"version"}, "ployd-edge ", ""},
		{[]string{"help"}, "usage: ployd-edge", ""},
		{[]string{"-h"}, "usage: ployd-edge", ""},
		{[]string{"--help"}, "usage: ployd-edge", ""},
		{[]string{"bogus"}, "", `unknown command "bogus"`},
		{[]string{"gc", "--bogus"}, "", `unknown gc flag "--bogus"`},
		{[]string{"gc", "--grace-hours"}, "", "needs a value"},
		{[]string{"gc", "--grace-hours", "x"}, "", "invalid digit"},
	} {
		var out bytes.Buffer
		err := run(context.Background(), tc.args, &out)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%v: %v", tc.args, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%v: err %v, want %q", tc.args, err, tc.wantErr)
		}
		if !strings.Contains(out.String(), tc.out) {
			t.Errorf("%v: output %q, want %q", tc.args, out.String(), tc.out)
		}
	}
}

func TestBadConfigIsAnError(t *testing.T) {
	t.Setenv("PLOYD_EDGE_MEMORY_CACHE_MB", "lots")
	err := run(context.Background(), []string{"serve"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "must be a number of MiB") {
		t.Errorf("err = %v", err)
	}
	t.Setenv("PLOYD_EDGE_MEMORY_CACHE_MB", "")
	t.Setenv("PLOYD_EDGE_CLUSTER_CIDRS", "10.0.0.0/8,nope")
	if err := run(context.Background(), []string{"gc"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "bad CIDR") {
		t.Errorf("err = %v", err)
	}
}
