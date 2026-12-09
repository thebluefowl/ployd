// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// WP-13 part a: a signed push of the Express fixture builds an image in
// the build pod (Railpack plan + the pod's rootless BuildKit sidecar),
// pushes it to the bundled registry, records the digest on the build row
// and a node-server release naming the image by digest; the registry
// holds a manifest with exactly that digest.

const (
	expressRepo = "acme/express-app"
	expressSlug = "express-app"
	// The first server build pulls the Railpack frontend, base images and
	// Node.js, and runs npm install.
	serverBuildTimeout = 15 * time.Minute
)

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func TestServerImageBuildPushesToRegistry(t *testing.T) {
	installChart(t)
	api := &apiClient{
		fw:    portForward(t, namespace, "svc/"+release+"-api", 80),
		token: env("PLOYD_E2E_BOOTSTRAP_TOKEN", "ployd-dev-bootstrap-token-e2e"),
		http:  &http.Client{Timeout: 30 * time.Second},
	}
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			dumpDiagnostics(t, "server-image", extra...)
		}
	})
	waitFor(t, 2*time.Minute, "the API to accept the bootstrap token", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/me", nil, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		return nil
	})
	var teams struct {
		Items []struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
		} `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/teams", nil, &teams)
	if len(teams.Items) == 0 {
		t.Fatal("the bootstrap user has no team")
	}
	team := teams.Items[0]
	installation := fakeInstallation(t, gh, expressRepo)
	owner, name, _ := strings.Cut(expressRepo, "/")
	var p project
	code, body, err := api.do(http.MethodPost, "/api/v1/teams/"+team.ID+"/projects", map[string]any{
		"name": expressSlug, "slug": expressSlug,
		"repo": map[string]any{"owner": owner, "name": name, "installationId": installation},
	}, &p)
	switch {
	case err == nil && code == http.StatusCreated:
	case err == nil && code == http.StatusConflict:
		p = findProject(t, api, team.ID, expressSlug)
	default:
		t.Fatalf("create project: %d %v\n%s", code, err, body)
	}

	sha := fakePush(t, gh, map[string]any{"repo": expressRepo, "branch": "main"})
	lastBuild = waitForServerBuild(t, api, p.ID, sha)

	// The build row has the digest; the release names the image by it.
	row := psql(t, fmt.Sprintf(`SELECT b.image_digest, r.image_ref, r.workload, r.port, coalesce(r.health_path, '')
		FROM builds b JOIN releases r ON r.id = coalesce(b.reused_release_id, b.release_id) WHERE b.id = '%s'`, lastBuild))
	f := strings.Split(row, "|")
	if len(f) != 5 {
		t.Fatalf("build/release row %q", row)
	}
	digest, ref := f[0], f[1]
	repo := "ployd-registry." + namespace + ":5000/" + team.Slug + "/" + expressSlug
	if !digestRE.MatchString(digest) || ref != repo+"@"+digest || f[2] != "node-server" || f[3] != "3000" || f[4] != "/healthz" {
		t.Fatalf("build/release row %q (want image %s@<digest>, node-server, 3000, /healthz)", row, repo)
	}
	t.Logf("pushed %s", ref)

	// The registry has that manifest, and its bytes hash to the digest.
	reg := portForward(t, namespace, "svc/ployd-registry", 5000)
	req, _ := http.NewRequest(http.MethodGet, "http://"+reg.addr()+"/v2/"+team.Slug+"/"+expressSlug+"/manifests/"+digest, nil)
	req.Header.Set("Accept", strings.Join([]string{
		"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
	}, ", "))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("registry manifest %s: %d %s", digest, resp.StatusCode, b)
	}
	sum := sha256.Sum256(b)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != digest || resp.Header.Get("Docker-Content-Digest") != digest {
		t.Fatalf("manifest digest %s (header %s), build row %s", got, resp.Header.Get("Docker-Content-Digest"), digest)
	}
	// Tagged by release too, for people reading the registry.
	treq, _ := http.NewRequest(http.MethodGet, "http://"+reg.addr()+"/v2/"+team.Slug+"/"+expressSlug+"/tags/list", nil)
	tresp, err := http.DefaultClient.Do(treq)
	if err == nil {
		defer tresp.Body.Close()
		tb, _ := io.ReadAll(tresp.Body)
		if !strings.Contains(string(tb), "rel_") {
			t.Errorf("no release tag in %s", tb)
		}
	}
}

// waitForServerBuild is waitForBuild with the server build's longer bound.
func waitForServerBuild(t *testing.T, api *apiClient, projectID, sha string) string {
	t.Helper()
	var id string
	waitFor(t, serverBuildTimeout, "the server build of "+sha[:12], func() error {
		var list struct {
			Items []build `json:"items"`
		}
		code, b, err := api.do(http.MethodGet, "/api/v1/projects/"+projectID+"/builds?branch=main&limit=50", nil, &list)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("list builds: %d %w %s", code, err, b)
		}
		for _, bl := range list.Items {
			if bl.CommitSHA != sha {
				continue
			}
			id = bl.ID
			switch bl.Status {
			case "succeeded":
				return nil
			case "failed", "cancelled":
				t.Fatalf("build %s %s: %s\n%s", bl.ID, bl.Status, bl.FailureReason, api.buildLog(bl.ID))
			}
			return fmt.Errorf("build %s is %s", bl.ID, bl.Status)
		}
		return fmt.Errorf("no build of %s yet", sha[:12])
	})
	return id
}

// psql runs one query in the dev Postgres and returns its unaligned row.
func psql(t *testing.T, query string) string {
	t.Helper()
	out, err := runE(time.Minute, "kubectl", "-n", namespace, "exec", "deploy/ployd-postgres", "--",
		"psql", "-U", "ployd", "-d", "ployd", "-tA", "-c", query)
	if err != nil {
		t.Fatalf("psql: %v\n%s", err, out)
	}
	return strings.TrimSpace(out)
}
