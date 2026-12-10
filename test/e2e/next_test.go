// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
	"github.com/thebluefowl/ployd/test/fixtures/gen"
)

// WP-15: Next.js and NestJS on kind.
//
//   - TestNextISR: test/fixtures/next-isr, whose next.config does not say
//     standalone, builds as a standalone node-server; its HTTPRoute sends
//     /_next/static and public/'s files to ployd-edge (served from the
//     release's static manifest) and the rest to the pods with the route
//     timeout from the largest maxDuration; an ISR page is rendered again
//     after revalidatePath (per replica until @ployd/next-cache).
//   - TestNestJSRollingUpdate: test/fixtures/nestjs passes its health
//     check and a new release rolls in with every request answered.
//   - TestNextAppShape: test/fixtures/next-app-shape builds and every
//     one of its routes answers through the Gateway: the middleware's
//     routes 401 without the session cookie and pass with it, the others
//     authenticate themselves, the traced .pptx is read.

// nextE2E skips unless PLOYD_E2E_NEXT=1: three framework builds do not fit
// the main e2e job's time, so CI runs them in job e2e-next.
func nextE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("PLOYD_E2E_NEXT") != "1" {
		t.Skip("PLOYD_E2E_NEXT=1 runs the Next.js and NestJS e2e tests (CI job e2e-next)")
	}
}

// edgeETag is the ETag ployd-edge gives a file: its blake3 hash.
var edgeETag = regexp.MustCompile(`^"[0-9a-f]{64}"$`)

// deployFixture creates the project, pushes main and waits for the page.
func deployFixture(t *testing.T, repo, slug, page, text string) (*apiClient, *forward, project, string, *http.Client, string) {
	t.Helper()
	nextE2E(t)
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, repo, slug)
	host := slug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	ns := teamNamespace(t, team)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			var extra []string
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,svc,httproute,penv,prel", "-o", "wide")
			rt, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "httproute", "-o", "yaml")
			logs, _ := runE(30*time.Second, "kubectl", "-n", ns, "logs", "-l", "ployd.dev/project="+p.ID, "--tail=100")
			dumpDiagnostics(t, slug, append(extra, out, rt, logs)...)
		}
	})
	sha := fakePush(t, gh, map[string]any{"repo": repo, "branch": "main"})
	lastBuild = waitForBuild(t, api, p.ID, sha)
	client := edgeClient(t)
	waitForPage(t, client, "https://"+host+page, text)
	return api, gh, p, ns, client, host
}

func get(t *testing.T, c *http.Client, u string, header map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	return resp, string(b)
}

var (
	stampRE      = regexp.MustCompile(`id="stamp">([^<]+)<`)
	nextStaticRE = regexp.MustCompile(`(/_next/static/[A-Za-z0-9_./-]+\.js)`)
)

func TestNextISR(t *testing.T) {
	_, _, p, ns, client, host := deployFixture(t, "acme/next-isr", "next-isr", "/", fixtures.NextISRText)
	base := "https://" + host

	// The route: static paths to ployd-edge, the rest to the app with
	// maxDuration (45 s on /api/health) as its timeout.
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "httproute", "-l", "ployd.dev/project="+p.ID,
		"-o", `jsonpath={range .items[0].spec.rules[*]}{.backendRefs[0].name}|{.timeouts.request}|{range .matches[*]}{.path.type}={.path.value},{end}{"\n"}{end}`)
	if err != nil || !strings.Contains(out, "ployd-edge||PathPrefix=/_next/static,Exact=/robots.txt,") || !strings.Contains(out, "|45s|") {
		t.Fatalf("route rules:\n%s %v", out, err)
	}

	// /_next/static and public/ come from ployd-edge (its blake3 ETag).
	_, home := get(t, client, base+"/", nil)
	m := nextStaticRE.FindStringSubmatch(home)
	if m == nil {
		t.Fatalf("no /_next/static script in the page:\n%.2000s", home)
	}
	for _, u := range []string{m[1], "/robots.txt"} {
		resp, body := get(t, client, base+u, nil)
		if resp.StatusCode != http.StatusOK || !edgeETag.MatchString(resp.Header.Get("ETag")) {
			t.Fatalf("GET %s: %d ETag %q %.200s (want ployd-edge's)", u, resp.StatusCode, resp.Header.Get("ETag"), body)
		}
	}
	checkImmutable(t, client, base+m[1])

	// ISR: the page is kept until revalidatePath, then rendered again.
	stamp := func() string {
		resp, body := get(t, client, base+"/isr", nil)
		sm := stampRE.FindStringSubmatch(body)
		if resp.StatusCode != http.StatusOK || sm == nil {
			t.Fatalf("GET /isr: %d %.300s", resp.StatusCode, body)
		}
		return sm[1]
	}
	first := stamp()
	if again := stamp(); again != first {
		// Two replicas each keep their own copy; one replica must repeat.
		if third := stamp(); third != first && third != again {
			t.Fatalf("the ISR page changes on every request: %s %s %s", first, again, third)
		}
	}
	waitFor(t, time.Minute, "revalidatePath to render /isr again", func() error {
		resp, body := get(t, client, base+"/api/revalidate", nil)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"revalidated":"/isr"`) {
			return fmt.Errorf("revalidate: %d %.200s", resp.StatusCode, body)
		}
		if s := stamp(); s != first {
			return nil
		}
		return fmt.Errorf("still %s", first)
	})
}

func TestNestJSRollingUpdate(t *testing.T) {
	_, gh, p, ns, client, host := deployFixture(t, "acme/nestjs", "nestjs", "/", "nestjs marker initial")
	base := "https://" + host
	if resp, body := get(t, client, base+"/health", nil); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("health: %d %s", resp.StatusCode, body)
	}
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy", "-l", "ployd.dev/project="+p.ID,
		"-o", "jsonpath={.items[0].spec.template.spec.containers[0].readinessProbe.httpGet.path}")
	if err != nil || strings.TrimSpace(out) != "/health" {
		t.Fatalf("readiness probe %q %v", out, err)
	}

	// Load during the rollout: every answer must be a 200.
	var stop atomic.Bool
	var mu sync.Mutex
	var bad []string
	var n atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				resp, err := client.Get(base + "/")
				n.Add(1)
				if err != nil {
					mu.Lock()
					bad = append(bad, err.Error())
					mu.Unlock()
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					mu.Lock()
					bad = append(bad, resp.Status)
					mu.Unlock()
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
	}
	sha := fakePush(t, gh, map[string]any{"repo": "acme/nestjs", "branch": "main", "message": "New marker",
		"files": map[string]string{"src/marker.ts": "export const marker = \"nestjs marker rolled\";\n"}})
	api := e2eAPI(t)
	waitForBuild(t, api, p.ID, sha)
	waitForPage(t, client, base+"/", "nestjs marker rolled")
	time.Sleep(5 * time.Second) // the old pods drain
	stop.Store(true)
	wg.Wait()
	if len(bad) > 0 {
		t.Fatalf("%d of %d requests failed during the rollout: %v", len(bad), n.Load(), bad[:min(len(bad), 10)])
	}
	t.Logf("%d requests during the rollout, all 200", n.Load())
}

// appRoutes are next-app-shape's route handlers by URL path (dynamic
// segments filled in), and whether the middleware guards each.
func appRoutes(t *testing.T) map[string]bool {
	t.Helper()
	files := fixtures.Bench("next-app-shape")
	guarded := []string{"/sections/", "/api/overview/", "/api/metrics/", "/api/files/", "/api/settings/",
		"/api/accounts/", "/api/projects/", "/api/tickets/", "/api/search/", "/api/schedules/"}
	out := map[string]bool{}
	err := fs.WalkDir(files, "app", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		base := path.Base(p)
		if !strings.HasPrefix(base, "route.") && !strings.HasPrefix(base, "page.") {
			return nil
		}
		var segs []string
		for _, s := range strings.Split(strings.TrimPrefix(path.Dir(p), "app"), "/") {
			switch {
			case s == "" || (strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")")):
			case strings.HasPrefix(s, "["):
				segs = append(segs, "e2e-1")
			default:
				segs = append(segs, s)
			}
		}
		u := "/" + strings.Join(segs, "/")
		g := u == "/"
		for _, pre := range guarded {
			g = g || strings.HasPrefix(u+"/", pre)
		}
		out[u] = g
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNextAppShape(t *testing.T) {
	_, _, _, _, client, host := deployFixture(t, "acme/next-app-shape", "next-app-shape", "/api/health", "")
	base := "https://" + host
	routes := appRoutes(t)
	if len(routes) < 170 {
		t.Fatalf("only %d routes found in the fixture", len(routes))
	}
	paths := make([]string, 0, len(routes))
	for u := range routes {
		paths = append(paths, u)
	}
	sort.Strings(paths)
	cookie := map[string]string{"Cookie": "app_session=e2e@example.com"}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var problems []string
	for _, u := range paths {
		resp, body := get(t, &noRedirect, base+u, cookie)
		// Every route answers: never a 404 or a server error (POST-only
		// routes answer GET with 405, self-authenticating ones with 401).
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode >= 500 {
			problems = append(problems, fmt.Sprintf("%s with the cookie: %d %.120s", u, resp.StatusCode, body))
		}
		if routes[u] {
			if resp.StatusCode == http.StatusUnauthorized {
				problems = append(problems, fmt.Sprintf("%s: 401 with the session cookie", u))
			}
			resp, _ := get(t, &noRedirect, base+u, nil)
			if want := http.StatusUnauthorized; strings.HasPrefix(u, "/api/") && resp.StatusCode != want {
				problems = append(problems, fmt.Sprintf("%s without the cookie: %d, want 401", u, resp.StatusCode))
			} else if !strings.HasPrefix(u, "/api/") && resp.StatusCode != http.StatusTemporaryRedirect && resp.StatusCode != http.StatusFound &&
				resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusPermanentRedirect {
				problems = append(problems, fmt.Sprintf("%s without the cookie: %d, want a redirect to /login", u, resp.StatusCode))
			}
		}
	}
	if len(problems) > 0 {
		t.Fatalf("%d of %d routes misbehave:\n%s", len(problems), len(paths), strings.Join(problems, "\n"))
	}
	// The traced .pptx is in the standalone output.
	resp, body := get(t, client, base+"/"+gen.SampleFileRoute, cookie)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"zip":true`) {
		t.Fatalf("sample file: %d %s", resp.StatusCode, body)
	}
	t.Logf("%d routes answered", len(paths))
}
