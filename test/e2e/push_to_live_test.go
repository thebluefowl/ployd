// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
)

// The wave goal: a signed push from the fake GitHub for the Vite fixture
// ends with its index.html and a hashed asset served over HTTPS at
// https://vite-spa.<main-domain>/ through Envoy Gateway and ployd-edge; a
// second push swaps the pointer while the old hashed asset keeps serving.

const (
	fixtureRepo  = "acme/vite-spa"
	projectSlug  = "vite-spa"
	buildTimeout = 8 * time.Minute
	serveTimeout = 3 * time.Minute
)

var jsAssetRE = regexp.MustCompile(`(?:src|href)="(/assets/[^"]+\.js)"`)

// project is the part of the API's Project the test reads.
type project struct {
	ID            string `json:"id"`
	Slug          string `json:"slug"`
	ProductionURL string `json:"productionUrl"`
}

type build struct {
	ID            string `json:"id"`
	CommitSHA     string `json:"commitSha"`
	Status        string `json:"status"`
	FailureReason string `json:"failureReason"`
}

func TestPushToLive(t *testing.T) {
	installChart(t)
	mainDomain := env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	host := projectSlug + "." + mainDomain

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
			dumpDiagnostics(t, "push-to-live", extra...)
		}
	})

	// The API is up and the bootstrap token works.
	waitFor(t, 2*time.Minute, "the API to accept the bootstrap token", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/me", nil, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		return nil
	})

	// Create the project from acme/vite-spa in the default team.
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
	team := teams.Items[0].ID
	installation := fakeInstallation(t, gh, fixtureRepo)
	owner, name, _ := strings.Cut(fixtureRepo, "/")
	var p project
	code, body, err := api.do(http.MethodPost, "/api/v1/teams/"+team+"/projects", map[string]any{
		"name": projectSlug,
		"slug": projectSlug,
		"repo": map[string]any{"owner": owner, "name": name, "installationId": installation},
	}, &p)
	switch {
	case err == nil && code == http.StatusCreated:
	case err == nil && code == http.StatusConflict:
		// A re-run on the same cluster: use the existing project.
		p = findProject(t, api, team, projectSlug)
	default:
		t.Fatalf("create project: %d %v\n%s", code, err, body)
	}
	t.Logf("project %s (%s) at %s", p.ID, p.Slug, p.ProductionURL)
	if u, err := url.Parse(p.ProductionURL); err == nil && u.Hostname() != "" && u.Hostname() != host {
		t.Errorf("productionUrl %s, want host %s", p.ProductionURL, host)
	}

	client := edgeClient(t)

	// First push: the fixture as committed.
	sha := fakePush(t, gh, map[string]any{"repo": fixtureRepo, "branch": "main"})
	lastBuild = waitForBuild(t, api, p.ID, sha)
	page := waitForPage(t, client, "https://"+host+"/", fixtures.ViteSPAText)
	asset1 := jsAsset(t, page)
	checkImmutable(t, client, "https://"+host+asset1)

	// Second push: a changed page and module, so a new hashed asset.
	index, err := os.ReadFile(filepath.Join(repoRoot(t), "test", "fixtures", "vite-spa", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	const second = "Hello again from the second push"
	sha2 := fakePush(t, gh, map[string]any{
		"repo": fixtureRepo, "branch": "main", "message": "Second push",
		"files": map[string]string{
			"index.html":     strings.Replace(string(index), fixtures.ViteSPAText, second, 1),
			"src/message.js": "export const message = \"fixture message v2\";\n",
		},
	})
	if sha2 == sha {
		t.Fatal("second push has the first push's SHA")
	}
	lastBuild = waitForBuild(t, api, p.ID, sha2)
	page = waitForPage(t, client, "https://"+host+"/", second)
	asset2 := jsAsset(t, page)
	if asset2 == asset1 {
		t.Errorf("the changed module kept its hashed name %s", asset1)
	}
	checkImmutable(t, client, "https://"+host+asset2)
	// The previous release's hashed asset still serves after the swap.
	checkImmutable(t, client, "https://"+host+asset1)
}

// waitFor retries f every 2s until it succeeds or timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, f func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := f()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s: %v", timeout, what, err)
		}
		time.Sleep(2 * time.Second)
	}
}

// fakeInstallation reads the App installation covering repo from the fake.
func fakeInstallation(t *testing.T, gh *forward, repo string) int64 {
	t.Helper()
	var st struct {
		Repos []struct {
			FullName       string `json:"fullName"`
			InstallationID int64  `json:"installationId"`
		} `json:"repos"`
	}
	resp, err := http.Get("http://" + gh.addr() + "/__fake/state")
	if err != nil {
		t.Fatalf("fake state: %v", err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	for _, r := range st.Repos {
		if r.FullName == repo && r.InstallationID != 0 {
			return r.InstallationID
		}
	}
	t.Fatalf("the fake has no installation for %s: %+v", repo, st)
	return 0
}

// fakePush asks the fake to (commit and) push; it returns the pushed SHA
// after checking ployd-api accepted the signed webhook.
func fakePush(t *testing.T, gh *forward, body map[string]any) string {
	t.Helper()
	var (
		resp *http.Response
		raw  []byte
		res  struct {
			SHA        string `json:"sha"`
			StatusCode int    `json:"statusCode"`
			Response   string `json:"response"`
			Error      string `json:"error"`
		}
	)
	// A webhook that never reached ployd-api (statusCode 0: no ready
	// endpoint behind the Service yet, e.g. right after a rollout) is sent
	// again for the same head. The commit, if the body asked for one, is
	// already made, so a retry only re-sends the push.
	deadline := time.Now().Add(time.Minute)
	for {
		b, _ := json.Marshal(body)
		var err error
		resp, err = http.Post("http://"+gh.addr()+"/__fake/push", "application/json", strings.NewReader(string(b)))
		if err != nil {
			t.Fatalf("fake push: %v", err)
		}
		raw, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		res.SHA, res.StatusCode, res.Response, res.Error = "", 0, "", ""
		_ = json.Unmarshal(raw, &res)
		if res.StatusCode != 0 || time.Now().After(deadline) {
			break
		}
		t.Logf("push webhook did not reach ployd-api (%s); sending it again", res.Error)
		body = map[string]any{"repo": body["repo"], "branch": body["branch"]}
		time.Sleep(2 * time.Second)
	}
	if resp.StatusCode != http.StatusOK || res.StatusCode/100 != 2 {
		t.Fatalf("push webhook not accepted: fake %d, api %d %s %s\n%s", resp.StatusCode, res.StatusCode, res.Response, res.Error, raw)
	}
	t.Logf("pushed %s (api answered %d)", res.SHA, res.StatusCode)
	return res.SHA
}

func findProject(t *testing.T, api *apiClient, team, slug string) project {
	t.Helper()
	var list struct {
		Items []project `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/teams/"+team+"/projects?limit=100", nil, &list)
	for _, p := range list.Items {
		if p.Slug == slug {
			return p
		}
	}
	t.Fatalf("project %s exists (409) but is not listed", slug)
	return project{}
}

// waitForBuild waits until a build of sha succeeded (or was skipped as
// identical to one that did) and returns its id. Creating the project may
// already have built the same commit, so any build of sha counts.
func waitForBuild(t *testing.T, api *apiClient, projectID, sha string) string {
	t.Helper()
	var id string
	waitFor(t, buildTimeout, "a build of "+sha[:12]+" to succeed", func() error {
		var list struct {
			Items []build `json:"items"`
		}
		code, b, err := api.do(http.MethodGet, "/api/v1/projects/"+projectID+"/builds?branch=main&limit=50", nil, &list)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("list builds: %d %w %s", code, err, b)
		}
		var states []string
		failed := 0
		mine := 0
		for _, bl := range list.Items {
			if bl.CommitSHA != sha {
				continue
			}
			mine++
			id = bl.ID
			states = append(states, bl.ID+"="+bl.Status)
			switch bl.Status {
			case "succeeded", "skipped":
				return nil
			case "failed", "cancelled":
				failed++
			}
		}
		if mine > 0 && failed == mine {
			t.Fatalf("every build of %s ended badly: %v\n%s", sha, states, api.buildLog(id))
		}
		return fmt.Errorf("builds of %s: %v", sha[:12], states)
	})
	return id
}

// edgeClient is an HTTPS client that sends every request to the Envoy
// Gateway data plane of Gateway "ployd" through a port-forward and trusts
// the kind dev CA; the URL's host gives SNI and the Host header.
func edgeClient(t *testing.T) *http.Client {
	t.Helper()
	var svc string
	waitFor(t, serveTimeout, "the Envoy data-plane Service of Gateway ployd", func() error {
		out, err := runE(30*time.Second, "kubectl", "get", "svc", "-A",
			"-l", "gateway.envoyproxy.io/owning-gateway-name=ployd",
			"-o", `jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		if f := strings.Fields(out); len(f) > 0 {
			svc = f[0]
			return nil
		}
		return fmt.Errorf("no Service yet")
	})
	ns, name, _ := strings.Cut(svc, "/")
	// The data-plane pod starts after its Service; a port-forward needs it
	// running.
	waitFor(t, serveTimeout, "the Envoy data-plane pod of Gateway ployd", func() error {
		out, err := runE(70*time.Second, "kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod",
			"-l", "gateway.envoyproxy.io/owning-gateway-name=ployd", "--timeout=60s")
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	})
	fw := portForward(t, ns, "svc/"+name, 443)

	pool := x509.NewCertPool()
	for _, key := range []string{`ca\.crt`, `tls\.crt`} {
		out, err := runE(30*time.Second, "kubectl", "-n", "cert-manager", "get", "secret", "ployd-dev-ca", "-o", "jsonpath={.data."+key+"}")
		if err != nil || out == "" {
			continue
		}
		pem, err := base64.StdEncoding.DecodeString(out)
		if err == nil {
			pool.AppendCertsFromPEM(pem)
		}
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, fw.addr())
		},
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

// waitForPage polls url until it answers 200 with text in the body.
func waitForPage(t *testing.T, c *http.Client, pageURL, text string) string {
	t.Helper()
	var page string
	waitFor(t, serveTimeout, pageURL+" to serve "+fmt.Sprintf("%q", text), func() error {
		resp, err := c.Get(pageURL)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), text) {
			return fmt.Errorf("%d: %.300s", resp.StatusCode, b)
		}
		page = string(b)
		return nil
	})
	return page
}

func jsAsset(t *testing.T, page string) string {
	t.Helper()
	m := jsAssetRE.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no hashed JS asset in the page:\n%s", page)
	}
	return m[1]
}

// checkImmutable fetches a hashed asset: 200 and cached forever.
func checkImmutable(t *testing.T, c *http.Client, assetURL string) {
	t.Helper()
	resp, err := c.Get(assetURL)
	if err != nil {
		t.Fatalf("GET %s: %v", assetURL, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET %s: %d", assetURL, resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("GET %s: Cache-Control %q, want immutable", assetURL, cc)
	}
}
