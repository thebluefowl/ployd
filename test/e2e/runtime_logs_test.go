// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// WP-20 part a, observability "off" (the kind profile): a deployed server
// app's logs come from the Kubernetes API, no Loki installed, through both
// the query endpoint and the live stream. The Express fixture prints
// "express-app listening on <port>" at start.
func TestRuntimeLogsFromTheKubernetesAPI(t *testing.T) {
	if os.Getenv("PLOYD_E2E_LOGS") == "" {
		t.Skip("PLOYD_E2E_LOGS=1 runs it (CI job e2e-predeploy): another server build would not fit the main e2e job")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, serverRepo, serverSlug)
	sha := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main"})
	waitForBuild(t, api, p.ID, sha)
	envID := productionEnv(t, api, p.ID).ID
	const want = "express-app listening on"

	waitFor(t, serveTimeout, "the environment's startup line in its runtime logs", func() error {
		var list struct {
			Items []struct {
				Pod  string `json:"pod"`
				Text string `json:"text"`
			} `json:"items"`
		}
		code, b, err := api.do(http.MethodGet, "/api/v1/environments/"+envID+"/logs?limit=200&start="+
			time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), nil, &list)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		for _, l := range list.Items {
			if strings.Contains(l.Text, want) && l.Pod != "" {
				return nil
			}
		}
		return fmt.Errorf("no %q in %s", want, b)
	})

	// The live stream replays from `since` and sends `log` events.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+api.fw.addr()+"/api/v1/environments/"+envID+
		"/logs/stream?q=listening&since="+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), nil)
	req.Header.Set("Authorization", "Bearer "+api.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream: %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data:") && strings.Contains(sc.Text(), want) {
			return
		}
	}
	t.Fatalf("the stream ended without the startup line: %v", sc.Err())
}
