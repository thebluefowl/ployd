// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
)

// WP-26: import the Finmo-shaped fixture. next-app-shape loses its
// ployd.toml, the project opts into GitHub write access, the import opens a
// pull request on the fake GitHub, the merge (fake) pushes, and the push
// deploys with the imported ployd.toml: the ten crons become repo jobs.
//
// It needs a Next.js standalone build, so it runs only with
// PLOYD_E2E_JOBS=1 (CI job e2e-drain-jobs, after the jobs test).
func TestVercelImportPullRequestDeploys(t *testing.T) {
	if os.Getenv("PLOYD_E2E_JOBS") != "1" {
		t.Skip("set PLOYD_E2E_JOBS=1 (needs Next.js standalone builds)")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, appRepo, appSlug)

	post := func(path string, body any) (int, []byte) {
		b, _ := json.Marshal(body)
		resp, err := http.Post("http://"+gh.addr()+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.Bytes()
	}
	original, err := fs.ReadFile(fixtures.Bench("next-app-shape"), "ployd.toml")
	if err != nil {
		t.Fatal(err)
	}
	// Leave the repository as the other tests expect it.
	t.Cleanup(func() {
		post("/__fake/commit", map[string]any{"repo": appRepo, "branch": "main", "message": "Restore ployd.toml",
			"files": map[string]*string{"ployd.toml": new(string(original))}})
	})
	if code, b := post("/__fake/commit", map[string]any{"repo": appRepo, "branch": "main", "message": "Leave Vercel",
		"files": map[string]*string{"ployd.toml": nil}}); code != http.StatusCreated {
		t.Fatalf("remove ployd.toml: %d %s", code, b)
	}

	api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{"githubWriteAccess": true}, nil)
	var pr struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	}
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/projects/"+p.ID+"/import/vercel/pull-request",
		map[string]any{"fromRepo": true}, &pr)
	t.Logf("pull request %d: %s", pr.Number, pr.URL)

	code, b := post("/__fake/merge-pull", map[string]any{"repo": appRepo, "number": pr.Number})
	var merged struct {
		SHA        string `json:"sha"`
		StatusCode int    `json:"statusCode"`
	}
	_ = json.Unmarshal(b, &merged)
	if code != http.StatusOK || merged.StatusCode/100 != 2 || merged.SHA == "" {
		t.Fatalf("merge: %d %s", code, b)
	}
	waitForBuild(t, api, p.ID, merged.SHA)

	waitFor(t, 3*time.Minute, "the ten imported repo jobs", func() error {
		var list struct {
			Items []e2eJob `json:"items"`
		}
		code, b, err := api.do(http.MethodGet, "/api/v1/projects/"+p.ID+"/jobs?limit=100", nil, &list)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("list jobs: %d %w %s", code, err, b)
		}
		var names []string
		for _, j := range list.Items {
			if j.DefinedInRepo {
				names = append(names, j.Name)
			}
		}
		sort.Strings(names)
		if strings.Join(names, ",") != strings.Join(appJobs, ",") {
			return fmt.Errorf("repo jobs %v", names)
		}
		return nil
	})
}
