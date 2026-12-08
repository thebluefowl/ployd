// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github_test

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	gh "github.com/google/go-github/v93/github"

	fake "github.com/thebluefowl/ployd/internal/fakes/github"
)

// untar reads a GitHub-style tarball: every entry under one top-level
// directory, which is returned with the regular files (path below it ->
// content).
func untar(t *testing.T, r io.Reader) (string, map[string]string) {
	t.Helper()
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	top, files := "", map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		dir, rest, _ := strings.Cut(h.Name, "/")
		if top == "" {
			top = dir
		} else if dir != top {
			t.Fatalf("entry %q outside top-level dir %q", h.Name, top)
		}
		if h.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			files[rest] = string(b)
		}
	}
	return top, files
}

func TestTarballCommitsAndBranches(t *testing.T) {
	f := newFake(t, nil)
	repo := f.AddRepo("acme", "web")
	inst := f.AddInstallation("acme", repo)
	first := f.SetFiles(repo, "main", "Initial", map[string][]byte{"index.html": []byte("v1"), "src/a.js": []byte("a")})
	if len(first) != 40 || f.Head(repo, "main") != first {
		t.Fatalf("head %q, commit %q", f.Head(repo, "main"), first)
	}
	second, err := f.Commit(repo, "main", "Change", map[string][]byte{"index.html": []byte("v2"), "src/a.js": nil})
	if err != nil || second == first {
		t.Fatalf("commit: %q %v", second, err)
	}
	if _, err := f.Commit(repo, "nope", "x", nil); err == nil {
		t.Error("commit on a missing branch succeeded")
	}
	c := installationClient(t, f, inst)
	ctx := context.Background()

	// go-github's archive link: a redirect to a download URL.
	link, _, err := c.Repositories.GetArchiveLink(ctx, "acme", "web", gh.Tarball, &gh.RepositoryContentGetOptions{Ref: first}, 0)
	if err != nil {
		t.Fatalf("archive link: %v", err)
	}
	resp, err := http.Get(link.String())
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("download: %v %v", resp, err)
	}
	top, files := untar(t, resp.Body)
	resp.Body.Close()
	if top != "acme-web-"+first[:7] || files["index.html"] != "v1" || files["src/a.js"] != "a" {
		t.Errorf("first commit: top %q files %v", top, files)
	}

	// A branch name resolves to its head; the old SHA is still served.
	for ref, want := range map[string]string{"main": "v2", second: "v2", first: "v1"} {
		link, _, err := c.Repositories.GetArchiveLink(ctx, "acme", "web", gh.Tarball, &gh.RepositoryContentGetOptions{Ref: ref}, 0)
		if err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
		resp, err := http.Get(link.String())
		if err != nil {
			t.Fatal(err)
		}
		_, files := untar(t, resp.Body)
		resp.Body.Close()
		if files["index.html"] != want {
			t.Errorf("%s: index.html %q, want %q", ref, files["index.html"], want)
		}
		if ref != first {
			if _, ok := files["src/a.js"]; ok {
				t.Errorf("%s: deleted file still there", ref)
			}
		}
	}

	// Without a token, or for an unknown ref, nothing.
	if resp, _ := http.Get(f.URL + "/repos/acme/web/tarball/main"); resp.StatusCode != 401 {
		t.Errorf("no token: %d", resp.StatusCode)
	}
	if _, resp, err := c.Repositories.GetArchiveLink(ctx, "acme", "web", gh.Tarball, &gh.RepositoryContentGetOptions{Ref: fake.RandomSHA()}, 0); err == nil || resp.StatusCode != 404 {
		t.Errorf("unknown ref: %v", err)
	}
	if resp, _ := http.Get(f.URL + "/__codeload/bogus"); resp.StatusCode != 404 {
		t.Errorf("bogus download token: %d", resp.StatusCode)
	}

	// Branch and commit lookups.
	br, _, err := c.Repositories.GetBranch(ctx, "acme", "web", "main", 0)
	if err != nil || br.GetCommit().GetSHA() != second {
		t.Errorf("branch: %v %v", br.GetCommit().GetSHA(), err)
	}
	cm, _, err := c.Repositories.GetCommit(ctx, "acme", "web", second, nil)
	if err != nil || cm.GetCommit().GetMessage() != "Change" || cm.Parents[0].GetSHA() != first {
		t.Errorf("commit: %+v %v", cm, err)
	}
}

// The same history gives the same SHAs, so a restarted fake agrees with
// itself.
func TestCommitSHAIsDeterministic(t *testing.T) {
	files := map[string][]byte{"a": []byte("1")}
	a, b := newFake(t, nil), newFake(t, nil)
	if a.SetFiles(a.AddRepo("o", "r"), "main", "m", files) != b.SetFiles(b.AddRepo("o", "r"), "main", "m", files) {
		t.Error("same content, different SHA")
	}
}

func TestPushHeadSendsTheBranchHead(t *testing.T) {
	rc := newReceiver(t)
	f := newFake(t, rc)
	repo := f.AddRepo("acme", "web")
	f.AddInstallation("acme", repo)
	first := f.SetFiles(repo, "main", "Initial", map[string][]byte{"a": []byte("1")})
	if _, err := f.PushHead(context.Background(), repo, "main"); err != nil {
		t.Fatal(err)
	}
	ev := rc.last().(*gh.PushEvent)
	if ev.GetAfter() != first || ev.GetBefore() != strings.Repeat("0", 40) || ev.GetHeadCommit().GetMessage() != "Initial" {
		t.Errorf("first push: after %s before %s", ev.GetAfter(), ev.GetBefore())
	}
	second, _ := f.Commit(repo, "main", "Second", map[string][]byte{"a": []byte("2")})
	if _, err := f.PushHead(context.Background(), repo, "main"); err != nil {
		t.Fatal(err)
	}
	ev = rc.last().(*gh.PushEvent)
	if ev.GetAfter() != second || ev.GetBefore() != first || ev.GetRef() != "refs/heads/main" {
		t.Errorf("second push: after %s before %s", ev.GetAfter(), ev.GetBefore())
	}
	if _, err := f.PushHead(context.Background(), repo, "nope"); err == nil {
		t.Error("push of a missing branch succeeded")
	}
}

func TestControlEndpoints(t *testing.T) {
	rc := newReceiver(t)
	f := fake.New(fake.Options{WebhookURL: rc.srv.URL, WebhookSecret: secret, Control: true})
	t.Cleanup(f.Close)
	repo := f.AddRepo("acme", "web")
	inst := f.AddInstallation("acme", repo)
	first := f.SetFiles(repo, "main", "Initial", map[string][]byte{"index.html": []byte("v1")})

	var st fake.ControlState
	getJSON(t, f.URL+"/__fake/state", &st)
	if len(st.Repos) != 1 || st.Repos[0].FullName != "acme/web" || st.Repos[0].InstallationID != inst.ID || st.Repos[0].Heads["main"] != first {
		t.Fatalf("state %+v", st)
	}

	var res fake.ControlPushResult
	if code := postJSON(t, f.URL+"/__fake/push", `{"repo":"acme/web","branch":"main"}`, &res); code != 200 {
		t.Fatalf("push: %d %+v", code, res)
	}
	if res.SHA != first || res.StatusCode != 202 || rc.last().(*gh.PushEvent).GetAfter() != first {
		t.Errorf("push result %+v", res)
	}
	// Push with a change: commits first, then pushes the new head.
	if code := postJSON(t, f.URL+"/__fake/push", `{"repo":"acme/web","message":"v2","files":{"index.html":"v2","new.txt":"n"}}`, &res); code != 200 {
		t.Fatalf("push with files: %d %+v", code, res)
	}
	if res.SHA == first || res.Before != first || rc.last().(*gh.PushEvent).GetAfter() != res.SHA {
		t.Errorf("push with files %+v", res)
	}
	c, _ := f.CommitAt(repo, res.SHA)
	if string(c.Files["index.html"]) != "v2" || string(c.Files["new.txt"]) != "n" {
		t.Errorf("committed files %v", c.Files)
	}
	var out map[string]string
	if code := postJSON(t, f.URL+"/__fake/commit", `{"repo":"acme/web","files":{"new.txt":null}}`, &out); code != 201 || out["sha"] == "" {
		t.Errorf("commit: %d %v", code, out)
	}
	if code := postJSON(t, f.URL+"/__fake/push", `{"repo":"acme/nope"}`, &out); code != 404 {
		t.Errorf("unknown repo: %d", code)
	}
	// A receiver that refuses is reported.
	f.SetWebhook(rc.srv.URL, "wrong")
	if code := postJSON(t, f.URL+"/__fake/push", `{"repo":"acme/web"}`, &res); code != 502 || res.StatusCode != 401 {
		t.Errorf("refused push: %d %+v", code, res)
	}
	// Without Control the endpoints do not exist.
	plain := newFake(t, nil)
	if resp, _ := http.Get(plain.URL + "/__fake/state"); resp.StatusCode != 404 {
		t.Errorf("control without Control: %d", resp.StatusCode)
	}
}

func getJSON(t *testing.T, u string, v any) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

func postJSON(t *testing.T, u, body string, v any) int {
	t.Helper()
	resp, err := http.Post(u, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(v)
	return resp.StatusCode
}

func TestOAuthFlowAndUserAPI(t *testing.T) {
	f := fake.New(fake.Options{OAuthClientID: "cid", OAuthClientSecret: "csec"})
	t.Cleanup(f.Close)
	pub := f.AddRepo("acme", "web")
	priv := f.AddRepo("acme", "secret")
	f.SetPrivate(priv, true)
	inst := f.AddInstallation("acme", pub, priv)
	f.AddUser(fake.User{Login: "alice", Email: "alice@users.noreply.github.com", Orgs: []string{"acme"}})
	f.SetOAuthUser("alice")

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Get(f.URL + "/login/oauth/authorize?client_id=cid&state=xyz&redirect_uri=" + url.QueryEscape("http://app.test/cb"))
	if err != nil || resp.StatusCode != 302 {
		t.Fatalf("authorize: %v %v", resp, err)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	code := loc.Query().Get("code")
	if loc.Host != "app.test" || loc.Query().Get("state") != "xyz" || code == "" {
		t.Fatalf("redirect %s", loc)
	}
	if resp, _ := noRedirect.Get(f.URL + "/login/oauth/authorize?client_id=other&redirect_uri=http://app.test/cb"); resp.StatusCode != 404 {
		t.Errorf("unknown client: %d", resp.StatusCode)
	}

	exchange := func(code, secret string, asJSON bool) map[string]string {
		form := url.Values{"client_id": {"cid"}, "client_secret": {secret}, "code": {code}}
		req, _ := http.NewRequest(http.MethodPost, f.URL+"/login/oauth/access_token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if asJSON {
			req.Header.Set("Accept", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out := map[string]string{}
		if asJSON {
			_ = json.NewDecoder(resp.Body).Decode(&out)
		} else {
			b, _ := io.ReadAll(resp.Body)
			v, _ := url.ParseQuery(string(b))
			for k := range v {
				out[k] = v.Get(k)
			}
		}
		return out
	}
	if out := exchange(code, "wrong", true); out["error"] != "incorrect_client_credentials" {
		t.Errorf("wrong secret: %v", out)
	}
	tok := exchange(code, "csec", true)["access_token"]
	if !strings.HasPrefix(tok, "gho_") {
		t.Fatalf("token %q", tok)
	}
	if out := exchange(code, "csec", false); out["error"] != "bad_verification_code" {
		t.Errorf("code reused: %v", out)
	}

	c := client(t, f, tok)
	ctx := context.Background()
	u, _, err := c.Users.Get(ctx, "")
	if err != nil || u.GetLogin() != "alice" {
		t.Fatalf("user: %v %v", u.GetLogin(), err)
	}
	orgs, _, err := c.Organizations.List(ctx, "", nil)
	if err != nil || len(orgs) != 1 || orgs[0].GetLogin() != "acme" {
		t.Errorf("orgs: %v %v", orgs, err)
	}
	if m, _, err := c.Organizations.GetOrgMembership(ctx, "", "acme"); err != nil || m.GetState() != "active" {
		t.Errorf("membership: %v %v", m, err)
	}
	if _, resp, err := c.Organizations.GetOrgMembership(ctx, "", "other"); err == nil || resp.StatusCode != 404 {
		t.Errorf("membership of another org: %v", err)
	}
	if ok, _, err := c.Organizations.IsMember(ctx, "acme", "alice"); err != nil || !ok {
		t.Errorf("is member: %v %v", ok, err)
	}
	if ok, _, _ := c.Organizations.IsMember(ctx, "acme", "mallory"); ok {
		t.Error("mallory is a member")
	}

	// The user's token reads the public repo with its permissions, not the
	// private one, and cannot write.
	r, _, err := c.Repositories.Get(ctx, "acme", "web")
	if err != nil || !r.GetPermissions().GetPull() || r.GetPermissions().GetPush() {
		t.Errorf("public repo as user: %+v %v", r.GetPermissions(), err)
	}
	if _, resp, err := c.Repositories.Get(ctx, "acme", "secret"); err == nil || resp.StatusCode != 404 {
		t.Errorf("private repo visible: %v", err)
	}
	if _, resp, err := c.Repositories.CreateStatus(ctx, "acme", "web", fake.RandomSHA(), gh.RepoStatus{State: new("success")}); err == nil || resp.StatusCode != 403 {
		t.Errorf("read-only user wrote a status: %v", err)
	}
	f.SetPermission(priv, "alice", fake.PermWrite)
	if _, _, err := c.Repositories.Get(ctx, "acme", "secret"); err != nil {
		t.Errorf("private repo with write: %v", err)
	}
	ins, _, err := c.Apps.ListUserInstallations(ctx, nil)
	if err != nil || len(ins) != 1 || ins[0].GetID() != inst.ID {
		t.Errorf("user installations: %v %v", ins, err)
	}
	repos, _, err := c.Apps.ListUserRepos(ctx, inst.ID, nil)
	if err != nil || repos.GetTotalCount() != 2 {
		t.Errorf("user installation repos: %v %v", repos, err)
	}

	// GitHub Enterprise layout (/api/v3/) answers the same.
	base := f.URL + "/api/v3/"
	ec, _ := gh.NewClient(gh.WithAuthToken(tok), gh.WithURLs(&base, &base))
	if u, _, err := ec.Users.Get(ctx, ""); err != nil || u.GetLogin() != "alice" {
		t.Errorf("/api/v3 user: %v", err)
	}
	// A minted token works without the web flow.
	if u, _, err := client(t, f, f.UserToken("bob")).Users.Get(ctx, ""); err != nil || u.GetLogin() != "bob" {
		t.Errorf("minted token: %v", err)
	}
}
