// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/db"
)

// WP-18 d: team namespaces on kind (CI job e2e-teams).
//
// TestSecondTeamIsolated: a second team gets its own namespace
// ployd-t-<slug> with PodSecurity "restricted" enforced, a ResourceQuota, a
// LimitRange and its NetworkPolicies; the Express fixture deploys into it
// (so the operator's pods pass "restricted"), a pod that is not restricted
// is refused there, and a pod in the second team cannot reach the first
// team's app Service, while a pod of the first team can (so the policy,
// not a missing service, is what blocks).

const teamBSlug = "e2e-team-b"

// restrictPod gives a test pod the security context the team namespaces'
// PodSecurity "restricted" profile demands.
func restrictPod(spec map[string]any) {
	spec["securityContext"] = map[string]any{"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000,
		"seccompProfile": map[string]any{"type": "RuntimeDefault"}}
	cs, _ := spec["containers"].([]any)
	for _, c := range cs {
		if m, ok := c.(map[string]any); ok {
			m["securityContext"] = map[string]any{"allowPrivilegeEscalation": false, "runAsNonRoot": true,
				"capabilities": map[string]any{"drop": []any{"ALL"}}, "seccompProfile": map[string]any{"type": "RuntimeDefault"}}
		}
	}
}

// ensureTeam creates the team through createTeam (WP-18 b) or, while
// that answers 501, the way ployd-api writes a team: the row and a "team"
// outbox row, straight into the dev Postgres.
func ensureTeam(t *testing.T, api *apiClient, slug string) string {
	t.Helper()
	var team struct {
		ID string `json:"id"`
	}
	code, body, err := api.do(http.MethodPost, "/api/v1/teams", map[string]any{"slug": slug, "name": "E2E team B"}, &team)
	switch {
	case err == nil && code == http.StatusCreated:
		return team.ID
	case err == nil && (code == http.StatusNotImplemented || code == http.StatusConflict):
	default:
		t.Fatalf("create team: %d %v %s", code, err, body)
	}
	id := db.NewID(db.PrefixTeam)
	sql := fmt.Sprintf(`WITH t AS (INSERT INTO teams (id, slug, name, namespace) VALUES ('%s', '%s', 'E2E team B', 'ployd-t-%s')
		ON CONFLICT (slug) DO NOTHING RETURNING id)
		INSERT INTO outbox (kind, object_id) SELECT 'team', id FROM t;
		SELECT id FROM teams WHERE slug = '%s';`, id, slug, slug, slug)
	out, err := runE(time.Minute, "kubectl", "-n", namespace, "exec", "deploy/ployd-postgres", "-c", "postgres", "--",
		"sh", "-c", `psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAq -v ON_ERROR_STOP=1 -c "$0"`, sql)
	if err != nil {
		t.Fatalf("insert team: %v %s", err, out)
	}
	lines := strings.Fields(out)
	if len(lines) == 0 || !strings.HasPrefix(lines[len(lines)-1], "team_") {
		t.Fatalf("team id: %q", out)
	}
	return lines[len(lines)-1]
}

// productionRunning waits for the project's production environment in ns to
// run a release.
func productionRunning(t *testing.T, ns, projectID string) {
	t.Helper()
	waitFor(t, serveTimeout, "the production environment of "+projectID+" to run", func() error {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "environments.ployd.dev", "-l", "ployd.dev/project="+projectID,
			"-o", `jsonpath={range .items[?(@.spec.kind=="production")]}{.status.phase}{end}`)
		if strings.TrimSpace(out) != "Running" {
			return fmt.Errorf("phase %q", out)
		}
		return nil
	})
}

// appService is host:port of the project's app Service.
func appService(t *testing.T, ns, projectID string) string {
	t.Helper()
	var hp string
	waitFor(t, probeTimeout, "the app Service of "+projectID, func() error {
		out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "svc", "-l", "ployd.dev/project="+projectID,
			"-o", `jsonpath={.items[0].metadata.name} {.items[0].spec.ports[0].port}`)
		f := strings.Fields(out)
		if err != nil || len(f) != 2 {
			return fmt.Errorf("%w %q", err, out)
		}
		hp = f[0] + "." + ns + ".svc.cluster.local:" + f[1]
		return nil
	})
	return hp
}

func TestSecondTeamIsolated(t *testing.T) {
	if os.Getenv("PLOYD_E2E_TEAMS") == "" {
		t.Skip("PLOYD_E2E_TEAMS=1 runs it (CI job e2e-teams): two more server builds would not fit the main e2e job")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	teamA := firstTeam(t, api)
	teamB := ensureTeam(t, api, teamBSlug)
	nsA := teamNamespace(t, teamA)
	nsB := teamNamespace(t, teamB)
	if nsB != "ployd-t-"+teamBSlug || nsA == nsB {
		t.Fatalf("namespaces %q and %q", nsA, nsB)
	}
	t.Cleanup(func() {
		if t.Failed() {
			var extra []string
			for _, ns := range []string{nsA, nsB} {
				out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,svc,netpol,resourcequota,limitrange,penv", "-o", "wide")
				ev, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "events", "--sort-by=.lastTimestamp")
				extra = append(extra, out, ev)
			}
			dumpDiagnostics(t, "teams", extra...)
		}
	})

	// The second team's namespace: restricted, quota, limits, policies.
	waitFor(t, probeTimeout, "the second team's namespace objects", func() error {
		out, err := runE(30*time.Second, "kubectl", "get", "namespace", nsB,
			"-o", `jsonpath={.metadata.labels.pod-security\.kubernetes\.io/enforce}`)
		if err != nil || strings.TrimSpace(out) != "restricted" {
			return fmt.Errorf("enforce label %q %w", out, err)
		}
		out, err = runE(30*time.Second, "kubectl", "-n", nsB, "get", "resourcequota/ployd-team-quota",
			"limitrange/ployd-team-limits", "networkpolicy/ployd-default-deny", "networkpolicy/ployd-allow", "-o", "name")
		if err != nil {
			return fmt.Errorf("%w %s", err, out)
		}
		return nil
	})

	// A pod that is not restricted is refused in the team namespace.
	plain := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "not-restricted", "namespace": nsB},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "c", "image": "busybox"}}}}
	b, _ := json.Marshal(plain)
	f := filepath.Join(t.TempDir(), "plain.json")
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runE(30*time.Second, "kubectl", "apply", "--dry-run=server", "-f", f); err == nil ||
		!strings.Contains(out, "PodSecurity") {
		t.Fatalf("a non-restricted pod was not refused: %v %s", err, out)
	}

	// The same app in both teams; each deploys into its own namespace.
	pA := ensureProject(t, api, gh, teamA, serverRepo, "teams-a")
	pB := ensureProject(t, api, gh, teamB, serverRepo, "teams-b")
	sha := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main"})
	waitForBuild(t, api, pA.ID, sha)
	waitForBuild(t, api, pB.ID, sha)
	productionRunning(t, nsA, pA.ID)
	productionRunning(t, nsB, pB.ID)
	out, err := runE(30*time.Second, "kubectl", "-n", nsB, "get", "pods", "-l", "ployd.dev/project="+pB.ID,
		"-o", `jsonpath={range .items[*]}{.status.phase}{"\n"}{end}`)
	if err != nil || !strings.Contains(out, "Running") {
		t.Fatalf("second team's app pods: %q %v", out, err)
	}

	// Team B cannot reach team A's app; team A's own pods can.
	svcA := appService(t, nsA, pA.ID)
	same := probe(t, nsA, "ployd-e2e-teams-same", []string{svcA})
	if same[svcA] != "open" {
		t.Fatalf("a pod of team A cannot reach its own app %s: %v", svcA, same)
	}
	cross := probe(t, nsB, "ployd-e2e-teams-cross", []string{svcA})
	if !strings.HasPrefix(cross[svcA], "closed") {
		t.Fatalf("a pod of team B reached team A's app %s: %v", svcA, cross)
	}
}
