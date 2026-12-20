// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package cli is the ployd command line (WP-27): a thin client over the REST
// API, using the generated types of internal/api/v1.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
)

// Env is everything the CLI takes from its surroundings, so tests can fake it.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Getenv         func(string) string
	ConfigDir      string        // os.UserConfigDir()
	Dir            string        // working directory
	GitRemote      func() string // URL of the origin remote, "" if none
	HTTPClient     *http.Client
	PollInterval   time.Duration // between job polls and stream reconnects
	Version        string
	ReadSecret     func(prompt string, stdin io.Reader, stderr io.Writer) (string, error)
}

type config struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// app is one invocation: its environment, flags shared by every command and
// the resolved server.
type app struct {
	Env
	ctx         context.Context
	url, token  string
	jsonOut     bool
	urlFlag     string
	tokenFlag   string
	projectFlag string
}

const usage = `usage: ployd <command> [flags]

commands:
  login          save the server URL and a personal access token
  deploy         build the project's branch and stream the build log
  logs           runtime logs of an environment (--follow to stream)
  env            ls | set | rm | pull environment variables
  jobs run       run a job now and print the result
  rollback       point an environment at an earlier release
  import vercel  convert vercel.json to ployd.toml

Every command takes --url, --token, --json; PLOYD_URL and PLOYD_TOKEN override
the saved config. Project commands take --project (id or slug), PLOYD_PROJECT,
a "project" in .ployd.json, or are resolved from the git origin remote.
`

// Run executes the CLI and returns the process exit code.
func Run(ctx context.Context, args []string, env Env) int {
	a := &app{Env: env, ctx: ctx}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(env.Stderr, usage)
		return 2
	}
	if args[0] == "version" {
		fmt.Fprintln(env.Stdout, env.Version)
		return 0
	}
	cmds := map[string]func(*app, []string) error{
		"login": cmdLogin, "deploy": cmdDeploy, "logs": cmdLogs, "env": cmdEnv,
		"jobs": cmdJobs, "rollback": cmdRollback, "import": cmdImport,
	}
	fn := cmds[args[0]]
	if fn == nil {
		fmt.Fprintf(env.Stderr, "ployd: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	if err := fn(a, args[1:]); err != nil {
		var u usageError
		if errors.As(err, &u) {
			fmt.Fprintf(env.Stderr, "ployd: %v\n", err)
			return 2
		}
		if !errors.Is(err, errReported) {
			fmt.Fprintf(env.Stderr, "ployd: %v\n", err)
		}
		return 1
	}
	return 0
}

type usageError string

func (e usageError) Error() string { return string(e) }

// errReported is a failure whose message was already printed.
var errReported = errors.New("reported")

// flags builds a FlagSet with the shared flags and returns it.
func (a *app) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.StringVar(&a.urlFlag, "url", "", "server URL (default PLOYD_URL or saved config)")
	fs.StringVar(&a.tokenFlag, "token", "", "API token (default PLOYD_TOKEN or saved config)")
	fs.BoolVar(&a.jsonOut, "json", false, "machine-readable output")
	fs.StringVar(&a.projectFlag, "project", "", "project id or slug")
	return fs
}

// parse allows flags and positional arguments in any order.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usageError(err.Error())
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func (a *app) configPath() string { return filepath.Join(a.ConfigDir, "ployd", "config.json") }

func (a *app) loadConfig() config {
	var c config
	if b, err := os.ReadFile(a.configPath()); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	return c
}

// connect resolves the server and token: flag, then environment, then config.
func (a *app) connect() error {
	c := a.loadConfig()
	pick := func(vals ...string) string {
		for _, v := range vals {
			if v != "" {
				return v
			}
		}
		return ""
	}
	a.url = strings.TrimRight(pick(a.urlFlag, a.Getenv("PLOYD_URL"), c.URL), "/")
	a.token = pick(a.tokenFlag, a.Getenv("PLOYD_TOKEN"), c.Token)
	if a.url == "" || a.token == "" {
		return errors.New("not logged in; run 'ployd login --url <server>'")
	}
	return nil
}

// start parses flags and connects; it returns the positional arguments.
func (a *app) start(name string, args []string, extra func(*flag.FlagSet)) ([]string, error) {
	fs := a.flags(name)
	if extra != nil {
		extra(fs)
	}
	pos, err := parse(fs, args)
	if err != nil {
		return nil, err
	}
	return pos, a.connect()
}

func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (a *app) table(header string, rows [][]string) {
	w := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, header)
	for _, r := range rows {
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	_ = w.Flush()
}

// ReadSecretFromTerminal prompts without echo on a terminal, else reads a line.
func ReadSecretFromTerminal(prompt string, stdin io.Reader, stderr io.Writer) (string, error) {
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(stderr, prompt)
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(stderr)
		return string(b), err
	}
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func cmdLogin(a *app, args []string) error {
	fs := a.flags("login")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	c := a.loadConfig()
	a.url = strings.TrimRight(firstNonEmpty(a.urlFlag, a.Getenv("PLOYD_URL"), c.URL), "/")
	a.token = firstNonEmpty(a.tokenFlag, a.Getenv("PLOYD_TOKEN"))
	if a.url == "" {
		return usageError("login needs --url <server> (or PLOYD_URL)")
	}
	if a.token == "" {
		t, err := a.ReadSecret("API token: ", a.Stdin, a.Stderr)
		if err != nil || t == "" {
			return errors.New("no token given (use --token, PLOYD_TOKEN or type it at the prompt)")
		}
		a.token = t
	}
	var me apiv1.Me
	if err := a.do(a.ctx, http.MethodGet, "/me", nil, nil, &me); err != nil {
		return fmt.Errorf("login failed: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(a.configPath()), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(config{URL: a.url, Token: a.token})
	if err := os.WriteFile(a.configPath(), b, 0o600); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(me)
	}
	fmt.Fprintf(a.Stdout, "Logged in to %s as %s\n", a.url, me.User.Name)
	return nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---- project and environment resolution

var remoteRe = regexp.MustCompile(`[:/]([^/:]+)/([^/]+?)(?:\.git)?/?$`)

func (a *app) allProjects() ([]apiv1.Project, error) {
	var me apiv1.Me
	if err := a.do(a.ctx, http.MethodGet, "/me", nil, nil, &me); err != nil {
		return nil, err
	}
	var all []apiv1.Project
	for _, m := range me.Memberships {
		cursor := ""
		for {
			q := url.Values{}
			if cursor != "" {
				q.Set("cursor", cursor)
			}
			var l apiv1.ProjectList
			if err := a.do(a.ctx, http.MethodGet, "/teams/"+m.Team.Id+"/projects", q, nil, &l); err != nil {
				return nil, err
			}
			all = append(all, l.Items...)
			if l.NextCursor == nil || *l.NextCursor == "" {
				break
			}
			cursor = *l.NextCursor
		}
	}
	return all, nil
}

// project resolves the project from --project, PLOYD_PROJECT, .ployd.json or
// the git origin remote.
func (a *app) project() (apiv1.Project, error) {
	ref := firstNonEmpty(a.projectFlag, a.Getenv("PLOYD_PROJECT"))
	if ref == "" {
		if b, err := os.ReadFile(filepath.Join(a.Dir, ".ployd.json")); err == nil {
			var l struct {
				Project string `json:"project"`
			}
			if json.Unmarshal(b, &l) == nil {
				ref = l.Project
			}
		}
	}
	var owner, name string
	if ref == "" {
		if m := remoteRe.FindStringSubmatch(a.GitRemote()); m != nil {
			owner, name = m[1], m[2]
		} else {
			return apiv1.Project{}, errors.New("no project: pass --project, set PLOYD_PROJECT, add .ployd.json {\"project\": \"<id>\"} or run in a git checkout of its repository")
		}
	}
	ps, err := a.allProjects()
	if err != nil {
		return apiv1.Project{}, err
	}
	for _, p := range ps {
		if ref != "" && (p.Id == ref || p.Slug == ref) ||
			ref == "" && strings.EqualFold(p.Repo.Owner, owner) && strings.EqualFold(p.Repo.Name, name) {
			return p, nil
		}
	}
	if ref == "" {
		ref = owner + "/" + name
	}
	return apiv1.Project{}, fmt.Errorf("no project matches %q", ref)
}

// environment returns envID, or the project's production environment.
func (a *app) environment(p apiv1.Project, envID string) (string, error) {
	if envID != "" {
		return envID, nil
	}
	var l apiv1.EnvironmentList
	if err := a.do(a.ctx, http.MethodGet, "/projects/"+p.Id+"/environments", url.Values{"kind": {"production"}}, nil, &l); err != nil {
		return "", err
	}
	if len(l.Items) == 0 {
		return "", fmt.Errorf("project %s has no production environment", p.Slug)
	}
	return l.Items[0].Id, nil
}
