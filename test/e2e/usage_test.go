// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// WP-22 (CI job e2e-usage): a team at its build-minute limit queues the next
// build and sees why; raising the limit starts it.
func TestBuildMinuteLimitQueuesBuilds(t *testing.T) {
	if os.Getenv("PLOYD_E2E_USAGE") == "" {
		t.Skip("PLOYD_E2E_USAGE=1 runs it (CI job e2e-usage): two more server builds would not fit the main e2e job")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := ensureTeam(t, api, "e2e-usage")
	t.Cleanup(func() {
		if t.Failed() {
			dumpDiagnostics(t, "usage")
		}
	})
	quota := func(minutes int) {
		api.must(t, http.StatusOK, http.MethodPut, "/api/v1/teams/"+team+"/quota", map[string]any{"buildMinutes": minutes}, nil)
	}
	quota(1) // a server build takes longer than a minute
	p := ensureProject(t, api, gh, team, serverRepo, "usage-a")
	sha := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main"})
	waitForBuild(t, api, p.ID, sha)

	// The minute is spent: the next build waits, with the reason.
	sha2 := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main", "message": "Second build",
		"files": map[string]string{"lib/assets/e2e-usage.txt": "second\n"}})
	var queued build
	var reason string
	waitFor(t, 2*time.Minute, "the second build to queue with a reason", func() error {
		var list struct {
			Items []struct {
				build
				QueueReason string `json:"queueReason"`
			} `json:"items"`
		}
		api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+p.ID+"/builds?limit=50", nil, &list)
		for _, b := range list.Items {
			if b.CommitSHA == sha2 && b.Status == "queued" && b.QueueReason != "" {
				queued, reason = b.build, b.QueueReason
				return nil
			}
		}
		return fmt.Errorf("no queued build of %s with a reason: %+v", sha2, list.Items)
	})
	if !strings.Contains(reason, "build-minute limit") {
		t.Fatalf("queue reason %q", reason)
	}
	var usage struct {
		Items []struct {
			Key     string `json:"key"`
			Warning bool   `json:"warning"`
		} `json:"items"`
		QueuedBuilds []build `json:"queuedBuilds"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/teams/"+team+"/usage", nil, &usage)
	if len(usage.QueuedBuilds) != 1 || usage.QueuedBuilds[0].ID != queued.ID {
		t.Fatalf("usage queued builds: %+v", usage.QueuedBuilds)
	}

	// A higher limit starts it.
	quota(600)
	waitForBuild(t, api, p.ID, sha2)
}
