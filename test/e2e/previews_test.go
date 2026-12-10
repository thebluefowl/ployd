// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// WP-12: previews on kind (CI job e2e-previews).
//
//   - TestPreviewCap: 12 pull requests on express-app with maxPreviews 10
//     and previewWhenFull sleep_lru never run more than 10 preview pods,
//     and waking a sleeping preview evicts the least recently used one.
//   - TestPreviewServeProtectAndClose: a vite-spa preview answers in under
//     20 s after its build; once protected, an anonymous request is sent
//     to sign in, a team member's sign-in and a share link open it; closing
//     the PR removes its Environment and posts the final status.
//   - TestForkPreviewWaitsForApproval: a fork PR does not build until a
//     member approves it.

// previewsE2E skips unless PLOYD_E2E_PREVIEWS=1: twelve server builds do
// not fit the main e2e job, so CI runs these in job e2e-previews.
func previewsE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("PLOYD_E2E_PREVIEWS") != "1" {
		t.Skip("PLOYD_E2E_PREVIEWS=1 runs the preview e2e tests (CI job e2e-previews)")
	}
}

// apiEnv is the part of the API's Environment the tests read.
type apiEnv struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	Hostname         string `json:"hostname"`
	URL              string `json:"url"`
	State            string `json:"state"`
	CurrentReleaseID string `json:"currentReleaseId"`
	CountsTowardCap  bool   `json:"countsTowardCap"`
	Ref              struct {
		Branch      string `json:"branch"`
		PullRequest int    `json:"pullRequest"`
	} `json:"ref"`
}

type prBuild struct {
	ID          string    `json:"id"`
	CommitSHA   string    `json:"commitSha"`
	Branch      string    `json:"branch"`
	PullRequest int       `json:"pullRequest"`
	Status      string    `json:"status"`
	FinishedAt  time.Time `json:"finishedAt"`
}

func listEnvs(t *testing.T, api *apiClient, projectID string) []apiEnv {
	t.Helper()
	var list struct {
		Items []apiEnv `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+projectID+"/environments?limit=100", nil, &list)
	return list.Items
}

func previewOf(envs []apiEnv, pr int) (apiEnv, bool) {
	for _, e := range envs {
		if e.Kind == "preview" && e.Ref.PullRequest == pr {
			return e, true
		}
	}
	return apiEnv{}, false
}

func prBuilds(t *testing.T, api *apiClient, projectID, branch string) []prBuild {
	t.Helper()
	var list struct {
		Items []prBuild `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+projectID+"/builds?limit=50&branch="+url.QueryEscape(branch), nil, &list)
	return list.Items
}

// fakePR sends a pull_request webhook through the fake; it returns the head SHA.
func fakePR(t *testing.T, gh *forward, body map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post("http://"+gh.addr()+"/__fake/pull-request", "application/json", strings.NewReader(string(b)))
	if err != nil {
		t.Fatalf("fake pull request: %v", err)
	}
	defer resp.Body.Close()
	var res struct {
		SHA        string `json:"sha"`
		StatusCode int    `json:"statusCode"`
		Response   string `json:"response"`
		Error      string `json:"error"`
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &res)
	if resp.StatusCode != http.StatusOK || res.StatusCode/100 != 2 {
		t.Fatalf("pull_request webhook not accepted: fake %d, api %d %s %s\n%s", resp.StatusCode, res.StatusCode, res.Response, res.Error, raw)
	}
	return res.SHA
}

func fakeGet(t *testing.T, gh *forward, path string, out any) {
	t.Helper()
	resp, err := http.Get("http://" + gh.addr() + path)
	if err != nil {
		t.Fatalf("fake %s: %v", path, err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("fake %s: %v", path, err)
	}
}

// setPreviewInstall sets the cap through PATCH /install. signIn is sent
// back as it stands so the install_settings row (read by ployd-build)
// gets the same numbers as the PloydConfig (read by ployd-api).
func setPreviewInstall(t *testing.T, api *apiClient, max int, whenFull string) {
	t.Helper()
	var cur map[string]any
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/install", nil, &cur)
	body := map[string]any{"maxPreviews": max, "previewWhenFull": whenFull}
	if si, ok := cur["signIn"]; ok {
		body["signIn"] = si
	}
	api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/install", body, nil)
}

func setProjectPreview(t *testing.T, api *apiClient, projectID string, protect bool) {
	t.Helper()
	api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/projects/"+projectID, map[string]any{
		"preview":    map[string]any{"mode": "pr"},
		"protection": map[string]any{"previews": protect},
	}, nil)
}

// previewPods counts the running, not terminating, app pods of the
// project's previews.
func previewPods(api *apiClient, t *testing.T, ns, projectID string) (int, error) {
	previews := map[string]bool{}
	for _, e := range listEnvs(t, api, projectID) {
		if e.Kind == "preview" {
			previews[e.ID] = true
		}
	}
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/project="+projectID,
		"-o", `jsonpath={range .items[*]}{.metadata.labels.ployd\.dev/environment} {.metadata.labels.ployd\.dev/component} {.status.phase} {.metadata.deletionTimestamp}{"\n"}{end}`)
	if err != nil {
		return 0, fmt.Errorf("%w: %s", err, out)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		// environment, phase; a component (pre-deploy pod) or a deletion
		// timestamp adds a field.
		if len(f) != 2 || !previews[f[0]] || f[1] != "Running" {
			continue
		}
		n++
	}
	return n, nil
}

func noRedirect(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}

func withJar(t *testing.T, c *http.Client) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	cp := *c
	cp.Jar = jar
	return &cp
}

func TestPreviewCap(t *testing.T) {
	previewsE2E(t)
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, serverRepo, serverSlug)
	ns := teamNamespace(t, team)
	setPreviewInstall(t, api, 10, "sleep_lru")
	setProjectPreview(t, api, p.ID, true)

	const first, count = 101, 12
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,pods,penv", "-o", "wide")
			dumpDiagnostics(t, "previews-cap", out)
		}
		for n := first; n < first+count; n++ {
			b, _ := json.Marshal(map[string]any{"repo": serverRepo, "number": n, "action": "closed", "headRef": "pr-" + strconv.Itoa(n)})
			if resp, err := http.Post("http://"+gh.addr()+"/__fake/pull-request", "application/json", strings.NewReader(string(b))); err == nil {
				_ = resp.Body.Close()
			}
		}
	})

	// Watch the preview pods for the whole test.
	var (
		mu   sync.Mutex
		peak int
		stop = make(chan struct{})
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Second):
			}
			n, err := previewPods(api, t, ns, p.ID)
			if err != nil {
				continue
			}
			mu.Lock()
			if n > peak {
				peak = n
				t.Logf("preview pods running: %d", n)
			}
			mu.Unlock()
		}
	}()
	defer func() { close(stop); <-done }()

	for n := first; n < first+count; n++ {
		fakePR(t, gh, map[string]any{"repo": serverRepo, "number": n, "action": "opened", "headRef": "pr-" + strconv.Itoa(n)})
	}
	// Every PR builds and gets a release; the cap decides which run.
	waitFor(t, time.Duration(count)*buildTimeout/2, "every PR preview to be deployed", func() error {
		envs := listEnvs(t, api, p.ID)
		var missing []string
		for n := first; n < first+count; n++ {
			e, ok := previewOf(envs, n)
			if !ok || e.CurrentReleaseID == "" {
				missing = append(missing, strconv.Itoa(n))
				continue
			}
			for _, b := range prBuilds(t, api, p.ID, "pr-"+strconv.Itoa(n)) {
				if b.Status == "failed" {
					t.Fatalf("PR %d's build failed\n%s", n, api.buildLog(b.ID))
				}
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("not deployed yet: %v", missing)
		}
		return nil
	})
	var asleep apiEnv
	waitFor(t, serveTimeout, "the previews to settle under the cap", func() error {
		running, sleeping := 0, 0
		for _, e := range listEnvs(t, api, p.ID) {
			if e.Kind != "preview" || e.State == "deleted" {
				continue
			}
			if e.CountsTowardCap {
				running++
			}
			if e.State == "sleeping" {
				sleeping++
				asleep = e
			}
		}
		if running > 10 {
			t.Fatalf("%d previews count toward a cap of 10", running)
		}
		if sleeping < count-10 {
			return fmt.Errorf("%d running, %d sleeping", running, sleeping)
		}
		return nil
	})
	// Waking a sleeping preview evicts the least recently used idle one.
	var woken apiEnv
	api.must(t, http.StatusAccepted, http.MethodPost, "/api/v1/environments/"+asleep.ID+"/wake", nil, &woken)
	if woken.State != "waking" && woken.State != "running" {
		t.Fatalf("wake under sleep_lru answered %q, want waking or running", woken.State)
	}
	waitFor(t, serveTimeout, "the woken preview to run", func() error {
		for _, e := range listEnvs(t, api, p.ID) {
			if e.ID == asleep.ID && e.State == "running" {
				return nil
			}
		}
		return fmt.Errorf("not running yet")
	})
	time.Sleep(30 * time.Second) // let any over-cap pod show
	mu.Lock()
	defer mu.Unlock()
	if peak > 10 {
		t.Fatalf("%d preview pods ran at once; the cap is 10", peak)
	}
	if peak == 0 {
		t.Fatal("no preview pod was ever seen running")
	}
	t.Logf("at most %d preview pods ran", peak)
}

func TestPreviewServeProtectAndClose(t *testing.T) {
	previewsE2E(t)
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, fixtureRepo, projectSlug)
	setProjectPreview(t, api, p.ID, false)
	const pr = 201
	branch := "pr-" + strconv.Itoa(pr)
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := runE(30*time.Second, "kubectl", "get", "penv", "-A", "-o", "wide")
			dumpDiagnostics(t, "previews-serve", out)
		}
	})

	sha := fakePR(t, gh, map[string]any{"repo": fixtureRepo, "number": pr, "action": "opened", "headRef": branch})
	var built prBuild
	waitFor(t, buildTimeout, "PR "+branch+"'s build to succeed", func() error {
		for _, b := range prBuilds(t, api, p.ID, branch) {
			if b.CommitSHA != sha {
				continue
			}
			switch b.Status {
			case "succeeded", "skipped":
				built = b
				return nil
			case "failed", "cancelled":
				t.Fatalf("PR build %s ended %s\n%s", b.ID, b.Status, api.buildLog(b.ID))
			}
		}
		return fmt.Errorf("not built yet")
	})
	env, ok := previewOf(listEnvs(t, api, p.ID), pr)
	if !ok {
		t.Fatalf("PR %d has no preview environment", pr)
	}
	client := edgeClient(t)
	pageURL := "https://" + env.Hostname + "/"
	const title = "Hello from the Ployd vite-spa fixture"
	start := built.FinishedAt
	if start.IsZero() {
		start = time.Now()
	}
	deadline := start.Add(20 * time.Second)
	for {
		resp, err := client.Get(pageURL)
		if err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.Contains(string(b), title) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the vite-spa preview %s did not answer within 20 s of its build (err %v)", pageURL, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("preview answered %s after its build", time.Since(start).Round(time.Millisecond))

	// Protect previews: anonymous requests are sent to sign in.
	setProjectPreview(t, api, p.ID, true)
	anon := noRedirect(client)
	waitFor(t, 2*time.Minute, "the protected preview to ask for sign-in", func() error {
		resp, err := anon.Get(pageURL)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		loc := resp.Header.Get("Location")
		if resp.StatusCode == http.StatusFound && strings.Contains(loc, "/api/v1/edge/auth") {
			return nil
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return nil
		}
		return fmt.Errorf("%d %s", resp.StatusCode, loc)
	})

	// A team member's sign-in: /edge/auth answers with a link for the edge.
	req, _ := http.NewRequest(http.MethodGet, "http://"+api.fw.addr()+"/api/v1/edge/auth?host="+url.QueryEscape(env.Hostname)+"&return=%2F", nil)
	req.Header.Set("Authorization", "Bearer "+api.token)
	resp, err := noRedirect(api.http).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	signIn := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.Contains(signIn, "/__ployd/auth?token=") {
		t.Fatalf("edge auth for a member: %d %q", resp.StatusCode, signIn)
	}
	member := withJar(t, client)
	waitForPage(t, member, signIn, title)

	// A share link opens it without signing in; a tampered one does not.
	var link struct {
		URL string `json:"url"`
	}
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/environments/"+env.ID+"/share-links", map[string]any{"expiresInSeconds": 600}, &link)
	waitForPage(t, withJar(t, client), link.URL, title)
	bad, _ := get(t, client, strings.Replace(link.URL, "token=v1.", "token=v1.x", 1), nil)
	if bad.StatusCode != http.StatusForbidden {
		t.Fatalf("a tampered share link answered %d, want 403", bad.StatusCode)
	}

	// Closing the PR removes the Environment and posts the final status.
	fakePR(t, gh, map[string]any{"repo": fixtureRepo, "number": pr, "action": "closed", "headRef": branch, "headSha": sha})
	waitFor(t, 2*time.Minute, "the preview to be deleted", func() error {
		var e apiEnv
		code, b, err := api.do(http.MethodGet, "/api/v1/environments/"+env.ID, nil, &e)
		if err != nil {
			return err
		}
		if code == http.StatusNotFound || (code == http.StatusOK && e.State == "deleted") {
			return nil
		}
		return fmt.Errorf("%d %s", code, b)
	})
	waitFor(t, 2*time.Minute, "the Environment resource to go", func() error {
		out, err := runE(30*time.Second, "kubectl", "get", "penv", "-A", "-o", `jsonpath={range .items[*]}{.spec.id}{"\n"}{end}`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		if strings.Contains(out, env.ID) {
			return fmt.Errorf("Environment %s still exists", env.ID)
		}
		return nil
	})
	waitFor(t, 2*time.Minute, "the final status on GitHub", func() error {
		var st []struct {
			State   string
			Context string
		}
		fakeGet(t, gh, "/__fake/statuses?repo="+url.QueryEscape(fixtureRepo)+"&sha="+sha, &st)
		final := false
		for _, s := range st {
			if s.Context == "ployd/preview" {
				final = s.State == "success"
			}
		}
		var deps []struct {
			Environment string
			Statuses    []struct{ State string }
		}
		fakeGet(t, gh, "/__fake/deployments?repo="+url.QueryEscape(fixtureRepo), &deps)
		inactive := false
		for _, d := range deps {
			if n := len(d.Statuses); n > 0 && strings.Contains(d.Environment, strconv.Itoa(pr)) {
				inactive = d.Statuses[n-1].State == "inactive"
			}
		}
		var comments []struct{ Body string }
		fakeGet(t, gh, "/__fake/comments?repo="+url.QueryEscape(fixtureRepo)+"&number="+strconv.Itoa(pr), &comments)
		if len(comments) != 1 {
			return fmt.Errorf("%d preview comments, want one updated in place", len(comments))
		}
		if !final || !inactive || !strings.Contains(comments[0].Body, "Deleted") {
			return fmt.Errorf("final status %v, deployment inactive %v, comment %.200q", final, inactive, comments[0].Body)
		}
		return nil
	})
}

func TestForkPreviewWaitsForApproval(t *testing.T) {
	previewsE2E(t)
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, fixtureRepo, projectSlug)
	setProjectPreview(t, api, p.ID, true)
	const pr = 202
	branch := "fork-" + strconv.Itoa(pr)
	sha := fakePR(t, gh, map[string]any{"repo": fixtureRepo, "number": pr, "action": "opened", "headRef": branch, "forkOwner": "mallory"})
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"repo": fixtureRepo, "number": pr, "action": "closed", "headRef": branch, "headSha": sha, "forkOwner": "mallory"})
		if resp, err := http.Post("http://"+gh.addr()+"/__fake/pull-request", "application/json", strings.NewReader(string(b))); err == nil {
			_ = resp.Body.Close()
		}
	})

	var waiting prBuild
	waitFor(t, time.Minute, "the fork PR's build to wait for approval", func() error {
		for _, b := range prBuilds(t, api, p.ID, branch) {
			if b.CommitSHA == sha {
				waiting = b
			}
		}
		if waiting.Status != "awaiting_approval" {
			return fmt.Errorf("build %q is %q", waiting.ID, waiting.Status)
		}
		return nil
	})
	time.Sleep(30 * time.Second)
	for _, b := range prBuilds(t, api, p.ID, branch) {
		if b.ID == waiting.ID && b.Status != "awaiting_approval" {
			t.Fatalf("the fork build moved to %q without approval", b.Status)
		}
	}
	if e, ok := previewOf(listEnvs(t, api, p.ID), pr); ok && e.CurrentReleaseID != "" {
		t.Fatalf("the fork preview has a release before approval: %+v", e)
	}

	api.must(t, http.StatusOK, http.MethodPost, "/api/v1/builds/"+waiting.ID+"/approve", nil, nil)
	waitFor(t, buildTimeout, "the approved fork build to succeed", func() error {
		for _, b := range prBuilds(t, api, p.ID, branch) {
			if b.ID != waiting.ID {
				continue
			}
			switch b.Status {
			case "succeeded", "skipped":
				return nil
			case "failed", "cancelled":
				t.Fatalf("approved fork build ended %s\n%s", b.Status, api.buildLog(b.ID))
			}
			return fmt.Errorf("%s", b.Status)
		}
		return fmt.Errorf("build %s not listed", waiting.ID)
	})
}
