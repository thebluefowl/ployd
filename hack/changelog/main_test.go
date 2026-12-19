// SPDX-License-Identifier: AGPL-3.0-only

package main

import "testing"

func TestRender(t *testing.T) {
	got := render([]string{"fix(api): x", "WP-23: external databases (#11)", "Review fixes", "feat: y", "WP-19b: jobs", ""})
	want := "## Work packages\n\n- WP-23: external databases (#11)\n- WP-19b: jobs\n\n" +
		"## Features\n\n- feat: y\n\n## Fixes\n\n- fix(api): x\n\n## Other\n\n- Review fixes\n\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
