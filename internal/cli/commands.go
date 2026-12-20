// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/vercelimport"
)

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func cmdDeploy(a *app, args []string) error {
	var branch, commit string
	var skipCache bool
	if _, err := a.start("deploy", args, func(fs *flag.FlagSet) {
		fs.StringVar(&branch, "branch", "", "branch to build (default: the production branch)")
		fs.StringVar(&commit, "commit", "", "full commit SHA on the branch")
		fs.BoolVar(&skipCache, "skip-cache", false, "build without reusing caches")
	}); err != nil {
		return err
	}
	p, err := a.project()
	if err != nil {
		return err
	}
	req := apiv1.CreateBuildJSONBody{Branch: firstNonEmpty(branch, p.ProductionBranch)}
	if commit != "" {
		req.CommitSha = &commit
	}
	if skipCache {
		req.SkipCache = &skipCache
	}
	var b apiv1.Build
	if err := a.do(a.ctx, http.MethodPost, "/projects/"+p.Id+"/builds", nil, req, &b); err != nil {
		return err
	}
	// Logs go to stdout, or to stderr when stdout carries the JSON result.
	logs := a.Stdout
	if a.jsonOut {
		logs = a.Stderr
	}
	fmt.Fprintf(logs, "Build %s of %s on %s (%s) %s\n", b.Id, p.Slug, b.Branch, short(b.CommitSha), b.Status)
	err = a.follow(a.ctx, "/builds/"+b.Id+"/logs", nil, func(event, data string) bool {
		if event == "end" {
			return true
		}
		var l apiv1.LogLine
		if json.Unmarshal([]byte(data), &l) == nil {
			fmt.Fprintln(logs, l.Text)
		}
		return false
	})
	if err != nil {
		return err
	}
	if err := a.do(a.ctx, http.MethodGet, "/builds/"+b.Id, nil, nil, &b); err != nil {
		return err
	}
	if a.jsonOut {
		if err := a.printJSON(b); err != nil {
			return err
		}
	}
	switch b.Status {
	case apiv1.BuildStatusSucceeded, apiv1.BuildStatusSkipped:
		msg := "Build " + string(b.Status)
		if b.ReleaseId != nil {
			msg += ", release " + *b.ReleaseId
		}
		fmt.Fprintln(logs, msg)
		return nil
	}
	if a.ctx.Err() != nil {
		return a.ctx.Err()
	}
	reason := string(b.Status)
	if b.FailureReason != nil {
		reason += ": " + *b.FailureReason
	}
	return fmt.Errorf("build %s %s", b.Id, reason)
}

func cmdLogs(a *app, args []string) error {
	var envID, since, q string
	var follow bool
	var limit int
	if _, err := a.start("logs", args, func(fs *flag.FlagSet) {
		fs.StringVar(&envID, "env", "", "environment id (default: production)")
		fs.BoolVar(&follow, "follow", false, "stream new lines until interrupted")
		fs.StringVar(&since, "since", "", "start time, RFC 3339")
		fs.StringVar(&q, "q", "", "keep lines containing this text")
		fs.IntVar(&limit, "limit", 100, "lines to show (without --follow)")
	}); err != nil {
		return err
	}
	p, err := a.project()
	if err != nil {
		return err
	}
	if envID, err = a.environment(p, envID); err != nil {
		return err
	}
	query := url.Values{}
	if since != "" {
		query.Set("since", since)
	}
	if q != "" {
		query.Set("q", q)
	}
	print := func(l apiv1.RuntimeLogLine) {
		if a.jsonOut {
			_ = json.NewEncoder(a.Stdout).Encode(l)
			return
		}
		pod := ""
		if l.Pod != nil {
			pod = *l.Pod + " "
		}
		fmt.Fprintf(a.Stdout, "%s %s%s\n", l.At.UTC().Format(time.RFC3339), pod, l.Text)
	}
	if follow {
		return a.follow(a.ctx, "/environments/"+envID+"/logs/stream", query, func(event, data string) bool {
			var l apiv1.RuntimeLogLine
			if (event == "" || event == "log") && json.Unmarshal([]byte(data), &l) == nil {
				print(l)
			}
			return false
		})
	}
	query = url.Values{"direction": {"forward"}, "limit": {strconv.Itoa(limit)}}
	if since != "" {
		query.Set("start", since)
	}
	if q != "" {
		query.Set("q", q)
	}
	var l apiv1.RuntimeLogList
	if err := a.do(a.ctx, http.MethodGet, "/environments/"+envID+"/logs", query, nil, &l); err != nil {
		return err
	}
	for _, line := range l.Items {
		print(line)
	}
	return nil
}

// ---- env

func cmdEnv(a *app, args []string) error {
	if len(args) == 0 {
		return usageError("usage: ployd env ls|set|rm|pull [flags]")
	}
	sub, args := args[0], args[1:]
	var scope, kind, file, reason string
	var reveal bool
	pos, err := a.start("env "+sub, args, func(fs *flag.FlagSet) {
		fs.StringVar(&scope, "scope", "", "production, preview or branch:<name> (default production; ls: all)")
		switch sub {
		case "set":
			fs.StringVar(&kind, "kind", "runtime", "build, runtime or runtime_public")
		case "pull":
			fs.BoolVar(&reveal, "reveal", false, "break-glass: read the secret values (audited, needs --reason)")
			fs.StringVar(&reason, "reason", "", "why the values are needed (10+ characters)")
			fs.StringVar(&file, "file", "", "write here instead of stdout (mode 0600)")
		}
	})
	if err != nil {
		return err
	}
	switch sub {
	case "ls", "set", "rm", "pull":
	default:
		return usageError("unknown env command " + strconv.Quote(sub))
	}
	p, err := a.project()
	if err != nil {
		return err
	}
	list := func(sc string) ([]apiv1.EnvVar, []string, error) {
		q := url.Values{}
		if sc != "" {
			q.Set("scope", sc)
		}
		var out struct {
			Items   []apiv1.EnvVar `json:"items"`
			Missing []string       `json:"missing"`
		}
		err := a.do(a.ctx, http.MethodGet, "/projects/"+p.Id+"/env-vars", q, nil, &out)
		return out.Items, out.Missing, err
	}
	find := func(sc, key string) (*apiv1.EnvVar, error) {
		vars, _, err := list(sc)
		for i := range vars {
			if vars[i].Key == key && vars[i].Scope == sc {
				return &vars[i], err
			}
		}
		return nil, err
	}
	if sub != "ls" && scope == "" {
		scope = "production"
	}
	switch sub {
	case "ls":
		vars, missing, err := list(scope)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"items": vars, "missing": missing})
		}
		var rows [][]string
		for _, v := range vars {
			rows = append(rows, []string{v.Key, string(v.Kind), v.Scope, v.UpdatedAt.UTC().Format(time.RFC3339)})
		}
		a.table("KEY\tKIND\tSCOPE\tUPDATED", rows)
		if len(missing) > 0 {
			fmt.Fprintf(a.Stdout, "missing (expected by .env.example): %s\n", strings.Join(missing, ", "))
		}
	case "set":
		if len(pos) < 1 || len(pos) > 2 {
			return usageError("usage: ployd env set KEY [VALUE] (value from stdin when omitted)")
		}
		val := ""
		if len(pos) == 2 {
			val = pos[1]
		} else {
			b, err := io.ReadAll(a.Stdin)
			if err != nil {
				return err
			}
			val = strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
		}
		cur, err := find(scope, pos[0])
		if err != nil {
			return err
		}
		var v apiv1.EnvVar
		verb := "created"
		if cur != nil {
			verb = "updated"
			body := map[string]any{"value": val}
			if flagSet(args, "kind") {
				body["kind"] = kind
			}
			err = a.do(a.ctx, http.MethodPatch, "/env-vars/"+cur.Id, nil, body, &v)
		} else {
			err = a.do(a.ctx, http.MethodPost, "/projects/"+p.Id+"/env-vars", nil,
				apiv1.EnvVarCreate{Key: pos[0], Value: &val, Kind: apiv1.EnvKind(kind), Scope: scope}, &v)
		}
		if err != nil {
			return err
		}
		if a.jsonOut {
			v.Value = nil
			return a.printJSON(v)
		}
		fmt.Fprintf(a.Stdout, "%s %s (%s, %s)\n", verb, v.Key, v.Scope, v.Kind)
	case "rm":
		if len(pos) != 1 {
			return usageError("usage: ployd env rm KEY [--scope S]")
		}
		cur, err := find(scope, pos[0])
		if err != nil {
			return err
		}
		if cur == nil {
			return fmt.Errorf("no variable %s in scope %s", pos[0], scope)
		}
		if err := a.do(a.ctx, http.MethodDelete, "/env-vars/"+cur.Id, nil, nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(a.Stdout, "removed %s (%s)\n", pos[0], scope)
	case "pull":
		if reveal && len(reason) < 10 {
			return usageError("--reveal needs --reason of at least 10 characters")
		}
		vars, _, err := list(scope)
		if err != nil {
			return err
		}
		var sb strings.Builder
		for _, v := range vars {
			if v.Scope != scope {
				continue
			}
			val := ""
			if reveal {
				var r apiv1.EnvVar
				if err := a.do(a.ctx, http.MethodPost, "/env-vars/"+v.Id+"/reveal", nil, map[string]string{"reason": reason}, &r); err != nil {
					return fmt.Errorf("reveal %s: %w", v.Key, err)
				}
				if r.Value != nil {
					val = *r.Value
				}
			}
			fmt.Fprintf(&sb, "%s=%s\n", v.Key, strconv.Quote(val))
		}
		if !reveal {
			fmt.Fprintln(a.Stderr, "values are sealed; wrote keys only (use --reveal --reason to read them, audited)")
		}
		if file == "" {
			_, err = io.WriteString(a.Stdout, sb.String())
			return err
		}
		return os.WriteFile(file, []byte(sb.String()), 0o600)
	}
	return nil
}

func flagSet(args []string, name string) bool {
	for _, s := range args {
		if s == "-"+name || s == "--"+name || strings.HasPrefix(s, "-"+name+"=") || strings.HasPrefix(s, "--"+name+"=") {
			return true
		}
	}
	return false
}

// ---- jobs

func cmdJobs(a *app, args []string) error {
	if len(args) == 0 || args[0] != "run" {
		return usageError("usage: ployd jobs run <job> [--timeout 5m]")
	}
	var timeout time.Duration
	pos, err := a.start("jobs run", args[1:], func(fs *flag.FlagSet) {
		fs.DurationVar(&timeout, "timeout", 10*time.Minute, "how long to wait for the run to finish")
	})
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageError("usage: ployd jobs run <job name or id> [--timeout 5m]")
	}
	p, err := a.project()
	if err != nil {
		return err
	}
	var jobs struct {
		Items []apiv1.Job `json:"items"`
	}
	if err := a.do(a.ctx, http.MethodGet, "/projects/"+p.Id+"/jobs", nil, nil, &jobs); err != nil {
		return err
	}
	var job *apiv1.Job
	for i, j := range jobs.Items {
		if j.Name == pos[0] || j.Id == pos[0] {
			job = &jobs.Items[i]
		}
	}
	if job == nil {
		return fmt.Errorf("no job %q in %s", pos[0], p.Slug)
	}
	var run apiv1.JobRun
	if err := a.do(a.ctx, http.MethodPost, "/jobs/"+job.Id+"/runs", nil, nil, &run); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	for run.Status == apiv1.JobRunStatusRunning && time.Now().Before(deadline) {
		select {
		case <-a.ctx.Done():
			return a.ctx.Err()
		case <-time.After(a.PollInterval):
		}
		if err := a.do(a.ctx, http.MethodGet, "/job-runs/"+run.Id, nil, nil, &run); err != nil {
			return err
		}
	}
	if a.jsonOut {
		if err := a.printJSON(run); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(a.Stdout, "Run %s of %s: %s\n", run.Id, job.Name, run.Status)
		if run.DurationMs != nil {
			fmt.Fprintf(a.Stdout, "Duration: %dms\n", *run.DurationMs)
		}
		if run.ExitCode != nil {
			fmt.Fprintf(a.Stdout, "Exit code: %d\n", *run.ExitCode)
		}
		if run.HttpStatus != nil {
			fmt.Fprintf(a.Stdout, "HTTP status: %d\n", *run.HttpStatus)
		}
		if run.Error != nil {
			fmt.Fprintf(a.Stdout, "Error: %s\n", *run.Error)
		}
		if run.Log != nil {
			fmt.Fprintf(a.Stdout, "%s\n", strings.TrimRight(*run.Log, "\n"))
		}
		if run.ResponseExcerpt != nil {
			fmt.Fprintf(a.Stdout, "%s\n", strings.TrimRight(*run.ResponseExcerpt, "\n"))
		}
	}
	if run.Status != apiv1.JobRunStatusSucceeded {
		return errReported
	}
	return nil
}

// ---- rollback

func cmdRollback(a *app, args []string) error {
	var envID string
	pos, err := a.start("rollback", args, func(fs *flag.FlagSet) {
		fs.StringVar(&envID, "env", "", "environment id (default: production)")
	})
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usageError("usage: ployd rollback [release]")
	}
	p, err := a.project()
	if err != nil {
		return err
	}
	if envID, err = a.environment(p, envID); err != nil {
		return err
	}
	target := ""
	if len(pos) == 1 {
		target = pos[0]
	} else {
		var l apiv1.ReleaseList
		if err := a.do(a.ctx, http.MethodGet, "/environments/"+envID+"/releases", nil, nil, &l); err != nil {
			return err
		}
		for _, r := range l.Items {
			if r.Current == nil || !*r.Current {
				target = r.Id
				break
			}
		}
		if target == "" {
			return errors.New("no earlier release to roll back to")
		}
	}
	var r apiv1.Release
	if err := a.do(a.ctx, http.MethodPost, "/environments/"+envID+"/rollback", nil, apiv1.RollbackJSONBody{ReleaseId: target}, &r); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(r)
	}
	fmt.Fprintf(a.Stdout, "Rolled back %s to %s as release %s\n", envID, target, r.Id)
	if r.EnvChanged != nil && *r.EnvChanged {
		fmt.Fprintln(a.Stderr, "warning: environment variables changed since that release; they keep today's values")
	}
	return nil
}

// ---- import vercel

// VercelConverter turns vercel.json (and package.json, possibly nil) into
// ployd.toml plus warnings. internal/vercelimport.Convert (WP-26) fits it.
type VercelConverter func(vercelJSON, pkgJSON []byte) (toml []byte, warnings []string, err error)

// Vercel converts for `ployd import vercel`; tests replace it.
var Vercel VercelConverter = vercelimport.Convert

func cmdImport(a *app, args []string) error {
	if len(args) == 0 || args[0] != "vercel" {
		return usageError("usage: ployd import vercel [--dir D] [--out FILE]")
	}
	fs := flag.NewFlagSet("import vercel", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	dir := fs.String("dir", a.Dir, "directory holding vercel.json")
	out := fs.String("out", "", "write ployd.toml here instead of stdout")
	if _, err := parse(fs, args[1:]); err != nil {
		return err
	}
	if Vercel == nil {
		return errors.New("import vercel is not available in this build yet")
	}
	vj, err := os.ReadFile(filepath.Join(*dir, "vercel.json"))
	if err != nil {
		return err
	}
	pj, _ := os.ReadFile(filepath.Join(*dir, "package.json"))
	toml, warns, err := Vercel(vj, pj)
	if err != nil {
		return err
	}
	for _, w := range warns {
		fmt.Fprintf(a.Stderr, "warning: %s\n", w)
	}
	if *out == "" {
		_, err = a.Stdout.Write(toml)
		return err
	}
	return os.WriteFile(*out, toml, 0o600)
}
