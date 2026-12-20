// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/cli"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden")

const (
	project = `{"id":"p1","teamId":"t1","slug":"web","name":"Web","repo":{"owner":"thebluefowl","name":"web","installationId":1},"productionBranch":"main","rootDirectory":".","preview":{"mode":"all"},"autoDeployPaused":false,"runtimePublicEnv":false,"protection":{"previews":true,"production":false},"productionUrl":"https://web.example.com","definedInRepo":[],"createdAt":"2026-01-01T00:00:00Z"}`
	envVars = `[{"id":"ev1","key":"API_URL","kind":"runtime","scope":"production","updatedAt":"2026-01-02T03:04:05Z"},{"id":"ev2","key":"SECRET","kind":"build","scope":"production","updatedAt":"2026-01-03T03:04:05Z"}]`
	release = `{"id":"%s","environmentId":"e1","source":"build","workload":"static","pinned":false,"current":%t,"createdAt":"2026-01-01T00:00:00Z"}`
)

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		fmt.Fprint(w, e+"\n\n")
	}
}

func fakeAPI(t *testing.T) *httptest.Server {
	var conns atomic.Int32
	var created atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j := func(code int, body string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
		apiErr := func(code int, c, m string) {
			j(code, fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, c, m))
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			apiErr(401, "unauthorized", "invalid token")
			return
		}
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v1") {
		case "GET /me":
			j(200, `{"user":{"id":"u1","name":"Ada"},"platformAdmin":false,"memberships":[{"team":{"id":"t1","slug":"acme","name":"Acme","namespace":"ployd-t-acme"},"roleId":"r","roleName":"dev","projectIds":[],"permissions":[]}]}`)
		case "GET /teams/t1/projects":
			j(200, `{"items":[`+project+`]}`)
		case "GET /projects/p1/environments":
			j(200, `{"items":[{"id":"e1","projectId":"p1","kind":"production","ref":{},"hostname":"web","url":"https://web.example.com","state":"running"}]}`)
		case "POST /projects/p1/builds":
			var req struct{ Branch string }
			_ = json.Unmarshal(body, &req)
			if req.Branch == "boom" {
				j(201, `{"id":"b2","projectId":"p1","commitSha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","branch":"boom","status":"queued","trigger":"manual","createdAt":"2026-01-01T00:00:00Z"}`)
				return
			}
			if req.Branch == "locked" {
				apiErr(403, "forbidden", "missing permission deploy:production")
				return
			}
			j(201, `{"id":"b1","projectId":"p1","commitSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","branch":"`+req.Branch+`","status":"queued","trigger":"manual","createdAt":"2026-01-01T00:00:00Z"}`)
		case "GET /builds/b1/logs":
			if r.Header.Get("Last-Event-ID") == "" {
				sse(w, "id: 1\nevent: log\ndata: {\"seq\":1,\"at\":\"2026-01-01T00:00:00Z\",\"stream\":\"stdout\",\"text\":\"installing\"}",
					"id: 2\nevent: log\ndata: {\"seq\":2,\"at\":\"2026-01-01T00:00:01Z\",\"stream\":\"stdout\",\"text\":\"building\"}")
				return // dropped before the end: the client must resume
			}
			sse(w, "id: 3\nevent: log\ndata: {\"seq\":3,\"at\":\"2026-01-01T00:00:02Z\",\"stream\":\"stdout\",\"text\":\"resumed after "+r.Header.Get("Last-Event-ID")+"\"}",
				"event: end\ndata: {\"status\":\"succeeded\"}")
		case "GET /builds/b1":
			j(200, `{"id":"b1","projectId":"p1","commitSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","branch":"main","status":"succeeded","trigger":"manual","releaseId":"r4","createdAt":"2026-01-01T00:00:00Z"}`)
		case "GET /builds/b2/logs":
			sse(w, "id: 1\nevent: log\ndata: {\"seq\":1,\"at\":\"2026-01-01T00:00:00Z\",\"stream\":\"stderr\",\"text\":\"npm ERR!\"}", "event: end\ndata: {\"status\":\"failed\"}")
		case "GET /builds/b2":
			j(200, `{"id":"b2","projectId":"p1","commitSha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","branch":"boom","status":"failed","failureReason":"exit status 1","trigger":"manual","createdAt":"2026-01-01T00:00:00Z"}`)
		case "GET /environments/e1/logs":
			qs := r.URL.Query()
			j(200, fmt.Sprintf(`{"items":[{"at":"2026-01-01T00:00:00Z","pod":"web-1","stream":"stdout","text":"listening on :8080"},{"at":"2026-01-01T00:00:05Z","pod":"web-1","stream":"stdout","text":"GET / 200 q=%s dir=%s"}]}`, qs.Get("q"), qs.Get("direction")))
		case "GET /environments/e1/logs/stream":
			if conns.Add(1) == 1 {
				sse(w, "id: 100\nevent: log\ndata: {\"at\":\"2026-01-01T00:00:00Z\",\"pod\":\"web-1\",\"text\":\"first\"}")
				return
			}
			sse(w, "id: 200\nevent: log\ndata: {\"at\":\"2026-01-01T00:00:01Z\",\"pod\":\"web-1\",\"text\":\"resumed after "+r.Header.Get("Last-Event-ID")+"\"}")
		case "GET /environments/nope/logs":
			apiErr(404, "not_found", "environment not found")
		case "GET /projects/p1/env-vars":
			items := envVars
			if created.Load() {
				items = envVars[:len(envVars)-1] + `,{"id":"ev3","key":"NEW","kind":"runtime","scope":"production","updatedAt":"2026-01-04T00:00:00Z"}]`
			}
			j(200, `{"items":`+items+`,"missing":["STRIPE_KEY"]}`)
		case "POST /projects/p1/env-vars":
			var req struct{ Key, Value, Kind, Scope string }
			_ = json.Unmarshal(body, &req)
			if req.Scope == "preview" {
				apiErr(403, "forbidden", "missing permission secrets:preview")
				return
			}
			created.Store(true)
			j(201, fmt.Sprintf(`{"id":"ev3","key":%q,"kind":%q,"scope":%q,"updatedAt":"2026-01-04T00:00:00Z"}`, req.Key, req.Kind, req.Scope))
		case "PATCH /env-vars/ev1":
			j(200, fmt.Sprintf(`{"id":"ev1","key":"API_URL","kind":"runtime","scope":"production","updatedAt":"2026-01-05T00:00:00Z","patched":%s}`, body))
		case "DELETE /env-vars/ev2":
			w.WriteHeader(204)
		case "POST /env-vars/ev1/reveal", "POST /env-vars/ev2/reveal":
			id := strings.Split(r.URL.Path, "/")[4]
			j(200, fmt.Sprintf(`{"id":%q,"key":"X","kind":"runtime","scope":"production","value":"v-%s\"q","updatedAt":"2026-01-05T00:00:00Z"}`, id, id))
		case "GET /projects/p1/jobs":
			j(200, `{"items":[{"id":"j1","projectId":"p1","name":"nightly","type":"command","timeoutSeconds":60,"retries":0,"enabled":true,"definedInRepo":false},{"id":"j2","projectId":"p1","name":"flaky","type":"command","timeoutSeconds":60,"retries":0,"enabled":true,"definedInRepo":false}]}`)
		case "POST /jobs/j1/runs":
			j(202, `{"id":"run1","jobId":"j1","status":"running","trigger":"manual","startedAt":"2026-01-01T00:00:00Z"}`)
		case "GET /job-runs/run1":
			j(200, `{"id":"run1","jobId":"j1","status":"succeeded","trigger":"manual","startedAt":"2026-01-01T00:00:00Z","durationMs":1500,"exitCode":0,"log":"done\n"}`)
		case "POST /jobs/j2/runs":
			j(202, `{"id":"run2","jobId":"j2","status":"failed","trigger":"manual","startedAt":"2026-01-01T00:00:00Z","durationMs":1500,"exitCode":3,"error":"command exited 3","log":"oops\n"}`)
		case "GET /environments/e1/releases":
			j(200, `{"items":[`+fmt.Sprintf(release, "r3", true)+`,`+fmt.Sprintf(release, "r2", false)+`,`+fmt.Sprintf(release, "r1", false)+`]}`)
		case "POST /environments/e1/rollback":
			var req struct{ ReleaseId string }
			_ = json.Unmarshal(body, &req)
			if req.ReleaseId == "r9" {
				apiErr(409, "release_not_in_environment", "release r9 does not belong to this environment")
				return
			}
			j(201, `{"id":"r5","environmentId":"e1","source":"rollback","rolledBackFrom":"`+req.ReleaseId+`","workload":"static","pinned":false,"current":true,"envChanged":true,"createdAt":"2026-01-01T00:00:00Z"}`)
		default:
			apiErr(404, "not_found", "no such route "+r.Method+" "+r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// stopWriter cancels the run once the stream has delivered its resumed line,
// which stands in for the user pressing Ctrl-C.
type stopWriter struct {
	*bytes.Buffer
	cancel func()
}

func (w *stopWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("resumed after 100")) {
		defer w.cancel()
	}
	return w.Buffer.Write(p)
}

// run executes the CLI against a fresh fake API and compares the combined
// output with testdata/<name>.golden.
func run(t *testing.T, name, stdin string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv := fakeAPI(t)
	cfg, work := t.TempDir(), t.TempDir()
	env := map[string]string{"PLOYD_URL": srv.URL, "PLOYD_TOKEN": "tok"}
	var out, errb bytes.Buffer
	e := cli.Env{
		Stdin: strings.NewReader(stdin), Stdout: &stopWriter{&out, cancel}, Stderr: &errb,
		Getenv:    func(k string) string { return env[k] },
		ConfigDir: cfg, Dir: work,
		GitRemote:    func() string { return "git@github.com:thebluefowl/web.git" },
		PollInterval: time.Millisecond, Version: "test",
		ReadSecret: func(string, io.Reader, io.Writer) (string, error) { return "tok", nil },
	}
	if strings.HasPrefix(name, "login") {
		delete(env, "PLOYD_TOKEN")
	}
	if name == "login_no_url" {
		delete(env, "PLOYD_URL")
	}
	if strings.HasPrefix(name, "import") {
		_ = os.WriteFile(filepath.Join(work, "vercel.json"), []byte(`{"a":1}`), 0o644)
	}
	if strings.HasPrefix(name, "import_vercel") {
		saved := cli.Vercel
		defer func() { cli.Vercel = saved }()
		cli.Vercel = nil
		if name == "import_vercel" {
			cli.Vercel = func(v, p []byte) ([]byte, []string, error) {
				return []byte("# from " + string(v) + "\n"), []string{"rewrites unsupported"}, nil
			}
		}
	}
	code := cli.Run(ctx, args, e)
	got := fmt.Sprintf("exit: %d\n--- stdout ---\n%s--- stderr ---\n%s", code, out.String(), errb.String())
	got = strings.ReplaceAll(got, srv.URL, "http://fake")
	got = strings.ReplaceAll(got, cfg, "<config>")
	if strings.HasPrefix(name, "login") && code == 0 {
		fi, err := os.Stat(filepath.Join(cfg, "ployd", "config.json"))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("config file: %v %v", fi, err)
		}
		b, _ := os.ReadFile(filepath.Join(cfg, "ployd", "config.json"))
		got += "--- config ---\n" + strings.ReplaceAll(string(b), srv.URL, "http://fake") + "\n"
	}
	path := filepath.Join("testdata", name+".golden")
	if *update {
		_ = os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != got {
		t.Errorf("%s mismatch\n--- want ---\n%s\n--- got ---\n%s", name, want, got)
	}
}

func TestGolden(t *testing.T) {
	for _, c := range []struct {
		name, stdin string
		args        []string
	}{
		{"login", "", []string{"login"}},
		{"login_bad_token", "", []string{"login", "--token", "wrong"}},
		{"login_no_url", "", []string{"login"}},
		{"deploy", "", []string{"deploy"}},
		{"deploy_json", "", []string{"deploy", "--json", "--branch", "feature"}},
		{"deploy_failed", "", []string{"deploy", "--branch", "boom"}},
		{"deploy_forbidden", "", []string{"deploy", "--branch", "locked"}},
		{"deploy_unknown_project", "", []string{"deploy", "--project", "nope"}},
		{"logs", "", []string{"logs", "--q", "GET"}},
		{"logs_follow", "", []string{"logs", "--follow"}},
		{"logs_not_found", "", []string{"logs", "--env", "nope"}},
		{"logs_unauthorized", "", []string{"logs", "--token", "bad"}},
		{"env_ls", "", []string{"env", "ls"}},
		{"env_ls_json", "", []string{"env", "ls", "--json"}},
		{"env_set_create", "s3cret\n", []string{"env", "set", "NEW"}},
		{"env_set_update", "", []string{"env", "set", "API_URL", "https://x", "--kind", "build"}},
		{"env_set_forbidden", "", []string{"env", "set", "K", "v", "--scope", "preview"}},
		{"env_rm", "", []string{"env", "rm", "SECRET"}},
		{"env_rm_missing", "", []string{"env", "rm", "NOPE"}},
		{"env_pull_sealed", "", []string{"env", "pull"}},
		{"env_pull_reveal", "", []string{"env", "pull", "--reveal", "--reason", "debugging prod incident"}},
		{"env_pull_reveal_no_reason", "", []string{"env", "pull", "--reveal"}},
		{"jobs_run", "", []string{"jobs", "run", "nightly"}},
		{"jobs_run_failed", "", []string{"jobs", "run", "flaky"}},
		{"jobs_run_unknown", "", []string{"jobs", "run", "ghost"}},
		{"rollback", "", []string{"rollback"}},
		{"rollback_explicit_json", "", []string{"rollback", "r1", "--json"}},
		{"rollback_conflict", "", []string{"rollback", "r9"}},
		{"import_vercel_unavailable", "", []string{"import", "vercel"}},
		{"import_vercel", "", []string{"import", "vercel"}},
		{"usage", "", nil},
		{"unknown_command", "", []string{"frobnicate"}},
	} {
		t.Run(c.name, func(t *testing.T) { run(t, c.name, c.stdin, c.args...) })
	}
}
