// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
)

// WP-21: a SQLite database deployed with the app, on the sqlite-app
// fixture (node:sqlite, a pre-deploy migration), with Litestream replicating
// to SeaweedFS (TestSQLiteApp):
//
//   - the pre-deploy migration reached the live file (the app serves rows),
//     and the production environment has a StatefulSet and no HPA;
//   - a row survives deleting the pod (restored from the replica);
//   - a pod killed -9 under a steady stream of writes loses at most about
//     two seconds of them;
//   - a command job's write lands in the live database (it runs in the pod);
//   - a second pod (scale-up) never holds the replica's Lease;
//   - point-in-time restore through the API drops later writes;
//   - a preview starts empty (never production's rows), sleeps, and wakes
//     with its data restored.
//
// Runs only with PLOYD_E2E_SQLITE=1 (CI job e2e-sqlite).

const (
	sqliteRepo = "acme/sqlite-app"
	sqliteSlug = "sqlite-app"
)

type sqliteRow struct {
	ID int    `json:"id"`
	V  string `json:"v"`
}

func sqliteRows(c *http.Client, host string) ([]sqliteRow, error) {
	resp, err := c.Get("https://" + host + "/rows")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var rows []sqliteRow
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &rows) != nil {
		return nil, fmt.Errorf("%d: %.200s", resp.StatusCode, b)
	}
	return rows, nil
}

func sqliteAdd(c *http.Client, host, v string) (int, error) {
	resp, err := c.Post("https://"+host+"/rows?v="+v, "text/plain", nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct {
		ID int `json:"id"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &out) != nil {
		return 0, fmt.Errorf("%d: %.200s", resp.StatusCode, b)
	}
	return out.ID, nil
}

func hasRow(rows []sqliteRow, v string) bool {
	for _, r := range rows {
		if r.V == v {
			return true
		}
	}
	return false
}

// waitRows waits for the app to answer /rows and want(rows) to hold.
func waitRows(t *testing.T, c *http.Client, host, what string, want func([]sqliteRow) bool) []sqliteRow {
	t.Helper()
	var rows []sqliteRow
	waitFor(t, 5*time.Minute, what, func() error {
		var err error
		if rows, err = sqliteRows(c, host); err != nil {
			return err
		}
		if !want(rows) {
			return fmt.Errorf("rows %v", rows)
		}
		return nil
	})
	return rows
}

func TestSQLiteApp(t *testing.T) {
	if os.Getenv("PLOYD_E2E_SQLITE") != "1" {
		t.Skip("set PLOYD_E2E_SQLITE=1 (CI job e2e-sqlite)")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, sqliteRepo, sqliteSlug)
	api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/projects/"+p.ID, map[string]any{"database": "sqlite"}, nil)
	domain := env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	host := sqliteSlug + "." + domain
	ns := teamNamespace(t, team)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "sts,pods,lease,hpa,jobs", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "pods")
			logs, _ := runE(30*time.Second, "kubectl", "-n", ns, "logs", "-l", "ployd.dev/project="+p.ID,
				"--all-containers", "--tail=200", "--prefix")
			dumpDiagnostics(t, "sqlite", append(extra, out, desc, logs)...)
		}
	})

	sha := fakePush(t, gh, map[string]any{"repo": sqliteRepo, "branch": "main"})
	lastBuild = waitForBuild(t, api, p.ID, sha)
	c := edgeClient(t)
	waitForPage(t, c, "https://"+host+"/", fixtures.SQLiteAppText)
	var prod apiEnv
	for _, e := range listEnvs(t, api, p.ID) {
		if e.Kind == "production" {
			prod = e
		}
	}
	crName := strings.Replace(prod.ID, "_", "-", 1)
	pod := crName + "-0"

	// The migration (pre-deploy init container) made the table the app reads.
	waitRows(t, c, host, "the migrated table", func([]sqliteRow) bool { return true })
	if out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "sts", crName, "-o", "name"); err != nil {
		t.Fatalf("no StatefulSet: %v %s", err, out)
	}
	if out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "hpa", crName, "-o", "name"); err == nil {
		t.Fatalf("a SQLite app must have no HPA: %s", out)
	}

	// Write, delete the pod: the data is restored from the replica.
	if _, err := sqliteAdd(c, host, "before-delete"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // past one sync
	if out, err := runE(2*time.Minute, "kubectl", "-n", ns, "delete", "pod", pod, "--wait=true"); err != nil {
		t.Fatalf("delete pod: %v %s", err, out)
	}
	waitRows(t, c, host, "the row to survive the pod", func(r []sqliteRow) bool { return hasRow(r, "before-delete") })

	// A command job's write reaches the live database.
	var job e2eJob
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/projects/"+p.ID+"/jobs", map[string]any{"name": "sqlite-write",
		"type": "command", "command": `node --input-type=module -e "import {DatabaseSync} from 'node:sqlite'; ` +
			`new DatabaseSync(process.env.DATABASE_URL.replace('file:', '')).prepare('INSERT INTO rows (v) VALUES (?)').run('from-job')"`}, &job)
	t.Cleanup(func() { _, _, _ = api.do(http.MethodDelete, "/api/v1/jobs/"+job.ID, nil, nil) })
	var run e2eCommandRun
	api.must(t, http.StatusAccepted, http.MethodPost, "/api/v1/jobs/"+job.ID+"/runs", nil, &run)
	if run = commandRun(t, api, run.ID, 5*time.Minute); run.Status != "succeeded" {
		t.Fatalf("command job: %+v", run)
	}
	waitRows(t, c, host, "the job's row", func(r []sqliteRow) bool { return hasRow(r, "from-job") })

	// A second pod never holds the Lease (the operator also scales back).
	_, _ = runE(30*time.Second, "kubectl", "-n", ns, "scale", "sts", crName, "--replicas=2")
	for i := 0; i < 10; i++ {
		holder, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "lease", crName+"-sqlite", "-o", "jsonpath={.spec.holderIdentity}")
		if h := strings.TrimSpace(holder); h != "" && !strings.HasPrefix(h, pod+"/") {
			t.Fatalf("the Lease is held by %q, not %s", h, pod)
		}
		ready, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "pod", crName+"-1", "-o",
			`jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
		if strings.TrimSpace(ready) == "True" {
			t.Fatal("a second pod became ready")
		}
		time.Sleep(2 * time.Second)
	}

	// kill -9 under a stream of writes loses at most about two seconds.
	var acked atomic.Int64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if id, err := sqliteAdd(c, host, "stream"); err == nil {
				acked.Store(int64(id))
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	time.Sleep(5 * time.Second)
	_, _ = runE(time.Minute, "kubectl", "-n", ns, "delete", "pod", pod, "--grace-period=0", "--force")
	time.Sleep(time.Second)
	close(stop)
	<-done
	rows := waitRows(t, c, host, "the app after kill -9", func([]sqliteRow) bool { return true })
	last := 0
	for _, r := range rows {
		last = max(last, r.ID)
	}
	if lost := int(acked.Load()) - last; lost > 25 { // 100 ms apart: 2 s is about 20 writes
		t.Fatalf("kill -9 lost %d acknowledged writes (last acked %d, last stored %d)", lost, acked.Load(), last)
	}

	// Point-in-time restore through the API drops the later writes.
	if _, err := sqliteAdd(c, host, "keep"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second)
	at := time.Now().UTC()
	time.Sleep(4 * time.Second)
	if _, err := sqliteAdd(c, host, "drop"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	api.must(t, http.StatusAccepted, http.MethodPost, "/api/v1/environments/"+prod.ID+"/database/restore",
		map[string]any{"timestamp": at.Format(time.RFC3339)}, nil)
	waitRows(t, c, host, "the restore", func(r []sqliteRow) bool { return hasRow(r, "keep") && !hasRow(r, "drop") })

	// A preview starts empty, sleeps, and wakes with its data.
	setPreviewInstall(t, api, 10, "sleep_lru")
	api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/install", map[string]any{"previewIdleMinutes": 1}, nil)
	setProjectPreview(t, api, p.ID, false)
	const pr = 1
	branch := "pr-" + strconv.Itoa(pr)
	prSHA := fakePR(t, gh, map[string]any{"repo": sqliteRepo, "number": pr, "action": "opened", "headRef": branch})
	waitFor(t, buildTimeout, "PR "+branch+"'s build", func() error {
		for _, b := range prBuilds(t, api, p.ID, branch) {
			if b.CommitSHA == prSHA && (b.Status == "succeeded" || b.Status == "skipped") {
				lastBuild = b.ID
				return nil
			}
		}
		return fmt.Errorf("not built yet")
	})
	var prev apiEnv
	waitFor(t, serveTimeout, "the preview", func() error {
		e, ok := previewOf(listEnvs(t, api, p.ID), pr)
		if !ok {
			return fmt.Errorf("no preview yet")
		}
		prev = e
		return nil
	})
	waitForPage(t, c, "https://"+prev.Hostname+"/", fixtures.SQLiteAppText)
	rows = waitRows(t, c, prev.Hostname, "the preview's own database", func([]sqliteRow) bool { return true })
	if len(rows) != 0 {
		t.Fatalf("a preview starts empty, not with production's rows: %v", rows)
	}
	if _, err := sqliteAdd(c, prev.Hostname, "preview-row"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*serveTimeout, "the preview to sleep", func() error {
		for _, e := range listEnvs(t, api, p.ID) {
			if e.ID == prev.ID && e.State == "sleeping" {
				return nil
			}
		}
		return fmt.Errorf("not asleep")
	})
	waitRows(t, c, prev.Hostname, "the woken preview's data", func(r []sqliteRow) bool { return hasRow(r, "preview-row") })
}
