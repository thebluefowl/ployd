// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/blues/jsonata-go"

	"github.com/thebluefowl/ployd/internal/alerting"
	"github.com/thebluefowl/ployd/internal/egress"
)

// WP-25 b: the step library. http, filter and delay are in steps.go.

// Limits of the library's steps.
const (
	MaxForEach     = 100 // items a for_each walks
	MaxNestedSteps = 10  // steps inside a branch arm or a for_each
	jsonataTimeout = 5 * time.Second
)

// RunInfo says whose run a step is part of. Steps that act on Ployd or on
// GitHub are bound to TeamID: they never reach another team's things.
type RunInfo struct {
	TeamID     string
	WorkflowID string
	RunID      string
	// Scope is what templates read (trigger, steps, secrets); composite
	// steps resolve their nested steps against it.
	Scope    map[string]any
	Registry *Registry
}

type runInfoKey struct{}

// WithRunInfo returns ctx carrying ri (the engine does this for each step).
func WithRunInfo(ctx context.Context, ri RunInfo) context.Context {
	return context.WithValue(ctx, runInfoKey{}, ri)
}

// RunInfoFrom is the RunInfo of the run ctx belongs to.
func RunInfoFrom(ctx context.Context) RunInfo {
	ri, _ := ctx.Value(runInfoKey{}).(RunInfo)
	return ri
}

// Lazy is implemented by step types whose input has keys the engine must
// not resolve templates in: JSONata expressions (they read the run's data
// themselves) and the nested step lists steps, then and else.
type Lazy interface{ Lazy() []string }

// Validator checks a step's input when the workflow is saved. Strings may
// still hold {{templates}}.
type Validator interface{ Validate(in map[string]any) error }

// nestedKeys hold the steps of branch and for_each.
var nestedKeys = []string{"steps", "then", "else"}

func isTemplate(v any) bool {
	s, ok := v.(string)
	return ok && tmplRE.MatchString(s)
}

// Platform is what the ployd step does to Ployd. Implementations refuse
// anything outside ri.TeamID and record the actor as the workflow.
type Platform interface {
	Deploy(ctx context.Context, ri RunInfo, projectID string) (map[string]any, error)
	Rollback(ctx context.Context, ri RunInfo, environmentID, releaseID string) (map[string]any, error)
	RunJob(ctx context.Context, ri RunInfo, jobID string) (map[string]any, error)
}

// GitHubOps is what the github step does, through the GitHub App
// installation of a project of the team that owns repo ("owner/name").
type GitHubOps interface {
	CreateIssue(ctx context.Context, ri RunInfo, repo, title, body string, labels []string) (map[string]any, error)
	Comment(ctx context.Context, ri RunInfo, repo string, number int, body string) (map[string]any, error)
	CommitStatus(ctx context.Context, ri RunInfo, repo, sha, state, name, description, targetURL string) (map[string]any, error)
}

// Integrations are the parts of an install the steps reach.
type Integrations struct {
	Notifier *alerting.Notifier
	Platform Platform
	GitHub   GitHubOps
}

// Configure registers the slack, email, github and ployd steps.
func (r *Registry) Configure(in Integrations) {
	if in.Notifier != nil {
		r.Register("slack", slackStep{in.Notifier})
		r.Register("email", emailStep{in.Notifier})
	}
	if in.GitHub != nil {
		r.Register("github", githubStep{in.GitHub})
	}
	if in.Platform != nil {
		r.Register("ployd", ployd{in.Platform})
	}
}

func str(in map[string]any, k string) string {
	s, _ := in[k].(string)
	return s
}

func need(in map[string]any, keys ...string) error {
	for _, k := range keys {
		if v, ok := in[k]; !ok || v == nil || v == "" {
			return fmt.Errorf("%s is required", k)
		}
	}
	return nil
}

func denied(err error) error {
	var d *egress.DeniedError
	if errors.As(err, &d) {
		return Permanent(err)
	}
	return err
}

// slackStep input: url (a Slack incoming-webhook URL, usually
// {{secrets.SLACK_URL}}) and text.
type slackStep struct{ n *alerting.Notifier }

func (slackStep) Validate(in map[string]any) error {
	if err := need(in, "url", "text"); err != nil {
		return fmt.Errorf("slack: %w", err)
	}
	if u := str(in, "url"); !isTemplate(u) {
		if err := alerting.ValidateTarget(alerting.KindSlack, u, true); err != nil {
			return fmt.Errorf("slack: url: %w", err)
		}
	}
	return nil
}

func (s slackStep) Run(ctx context.Context, in map[string]any) (Result, error) {
	if err := s.Validate(in); err != nil {
		return Result{}, Permanent(err)
	}
	if err := s.n.Slack(ctx, str(in, "url"), str(in, "text")); err != nil {
		return Result{}, denied(fmt.Errorf("slack: %w", err))
	}
	return Result{Output: map[string]any{"sent": true}}, nil
}

// emailStep input: to (addresses, a list or comma-separated), subject, body.
type emailStep struct{ n *alerting.Notifier }

func addrs(v any) string {
	if l, ok := v.([]any); ok {
		parts := make([]string, len(l))
		for i, e := range l {
			parts[i] = fmt.Sprint(e)
		}
		return strings.Join(parts, ",")
	}
	s, _ := v.(string)
	return s
}

func (emailStep) Validate(in map[string]any) error {
	if err := need(in, "to", "subject", "body"); err != nil {
		return fmt.Errorf("email: %w", err)
	}
	if to := addrs(in["to"]); !isTemplate(to) {
		if err := alerting.ValidateTarget(alerting.KindEmail, to, true); err != nil {
			return fmt.Errorf("email: to: %w", err)
		}
	}
	return nil
}

func (e emailStep) Run(_ context.Context, in map[string]any) (Result, error) {
	if err := e.Validate(in); err != nil {
		return Result{}, Permanent(err)
	}
	err := e.n.Mail(addrs(in["to"]), str(in, "subject"), str(in, "body"))
	if errors.Is(err, alerting.ErrNoMailServer) {
		return Result{}, Permanent(fmt.Errorf("email: %w", err))
	}
	if err != nil {
		return Result{}, fmt.Errorf("email: %w", err)
	}
	return Result{Output: map[string]any{"sent": true}}, nil
}

// githubStep input: action (create_issue, comment, commit_status), repo
// ("owner/name", a repository of one of the team's projects) and, by
// action: title, body, labels | number, body | sha, state, context,
// description, targetUrl.
type githubStep struct{ g GitHubOps }

func (githubStep) Validate(in map[string]any) error {
	if err := need(in, "repo"); err != nil {
		return fmt.Errorf("github: %w", err)
	}
	var need_ []string
	switch a := str(in, "action"); a {
	case "create_issue":
		need_ = []string{"title"}
	case "comment":
		need_ = []string{"number", "body"}
	case "commit_status":
		need_ = []string{"sha", "state"}
	default:
		return fmt.Errorf("github: action %q: use create_issue, comment or commit_status", a)
	}
	if err := need(in, need_...); err != nil {
		return fmt.Errorf("github: %w", err)
	}
	if s := str(in, "state"); in["action"] == "commit_status" && !isTemplate(s) &&
		s != "pending" && s != "success" && s != "failure" && s != "error" {
		return errors.New("github: state must be pending, success, failure or error")
	}
	return nil
}

func (g githubStep) Run(ctx context.Context, in map[string]any) (Result, error) {
	if err := g.Validate(in); err != nil {
		return Result{}, Permanent(err)
	}
	ri, repo := RunInfoFrom(ctx), str(in, "repo")
	var out map[string]any
	var err error
	switch str(in, "action") {
	case "create_issue":
		var labels []string
		if l, ok := in["labels"].([]any); ok {
			for _, e := range l {
				labels = append(labels, fmt.Sprint(e))
			}
		}
		out, err = g.g.CreateIssue(ctx, ri, repo, str(in, "title"), str(in, "body"), labels)
	case "comment":
		n, e := toInt(in["number"])
		if e != nil {
			return Result{}, Permanent(errors.New("github: number must be an issue or pull request number"))
		}
		out, err = g.g.Comment(ctx, ri, repo, n, str(in, "body"))
	default:
		out, err = g.g.CommitStatus(ctx, ri, repo, str(in, "sha"), str(in, "state"), str(in, "context"),
			str(in, "description"), str(in, "targetUrl"))
	}
	if err != nil {
		return Result{}, fmt.Errorf("github: %w", err)
	}
	return Result{Output: out}, nil
}

func toInt(v any) (int, error) {
	var n int
	_, err := fmt.Sscanf(fmt.Sprint(v), "%d", &n)
	return n, err
}

// ployd input: action (deploy, rollback, run_job) and projectId |
// environmentId and releaseId | jobId. Only the workflow's own team's
// things can be named.
type ployd struct{ p Platform }

func (ployd) Validate(in map[string]any) error {
	var keys []string
	switch a := str(in, "action"); a {
	case "deploy":
		keys = []string{"projectId"}
	case "rollback":
		keys = []string{"environmentId", "releaseId"}
	case "run_job":
		keys = []string{"jobId"}
	default:
		return fmt.Errorf("ployd: action %q: use deploy, rollback or run_job", a)
	}
	if err := need(in, keys...); err != nil {
		return fmt.Errorf("ployd: %w", err)
	}
	return nil
}

func (p ployd) Run(ctx context.Context, in map[string]any) (Result, error) {
	if err := p.Validate(in); err != nil {
		return Result{}, Permanent(err)
	}
	ri := RunInfoFrom(ctx)
	var out map[string]any
	var err error
	switch str(in, "action") {
	case "deploy":
		out, err = p.p.Deploy(ctx, ri, str(in, "projectId"))
	case "rollback":
		out, err = p.p.Rollback(ctx, ri, str(in, "environmentId"), str(in, "releaseId"))
	default:
		out, err = p.p.RunJob(ctx, ri, str(in, "jobId"))
	}
	if err != nil {
		return Result{}, fmt.Errorf("ployd: %w", err)
	}
	return Result{Output: out}, nil
}

// exprData is what a JSONata expression reads: the trigger, the outputs of
// earlier steps and, in for_each, item and index. Never the secrets.
func exprData(scope map[string]any) map[string]any {
	d := make(map[string]any, len(scope))
	for k, v := range scope {
		if k != "secrets" {
			d[k] = v
		}
	}
	return d
}

// checkExpr compiles a JSONata expression. Lambdas are refused: without
// them an expression cannot recurse, and the evaluator has no depth limit.
func checkExpr(expr string) (*jsonata.Expr, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, errors.New("expression is empty")
	}
	if strings.Contains(expr, "function") || strings.Contains(expr, "λ") {
		return nil, errors.New("expressions cannot define functions")
	}
	e, err := jsonata.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("expression %q: %w", expr, err)
	}
	return e, nil
}

// evalExpr evaluates a JSONata expression over data; undefined is nil.
func evalExpr(expr string, data map[string]any) (any, error) {
	e, err := checkExpr(expr)
	if err != nil {
		return nil, Permanent(err)
	}
	type out struct {
		v   any
		err error
	}
	ch := make(chan out, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- out{err: fmt.Errorf("expression failed: %v", r)}
			}
		}()
		v, err := e.Eval(data)
		ch <- out{v, err}
	}()
	select {
	case o := <-ch:
		if errors.Is(o.err, jsonata.ErrUndefined) {
			return nil, nil
		}
		if o.err != nil {
			return nil, Permanent(fmt.Errorf("expression %q: %w", expr, o.err))
		}
		// Normalise to plain JSON values.
		b, err := json.Marshal(o.v)
		if err != nil {
			return nil, Permanent(err)
		}
		var v any
		return v, json.Unmarshal(b, &v)
	case <-time.After(jsonataTimeout):
		return nil, Permanent(fmt.Errorf("expression %q took over %s", expr, jsonataTimeout))
	}
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	}
	return true
}

// condition evaluates in["condition"] as JSONata over the run's data.
func condition(ctx context.Context, in map[string]any) (bool, error) {
	v, err := evalExpr(str(in, "condition"), exprData(RunInfoFrom(ctx).Scope))
	return truthy(v), err
}

func checkCondition(in map[string]any) error {
	if _, err := checkExpr(str(in, "condition")); err != nil {
		return fmt.Errorf("condition: %w", err)
	}
	return nil
}

// transformStep input: expression, a JSONata expression over
// {trigger, steps}; output is {"result": value}. Example:
// steps.fetch.output.body.items[price > 10].name
type transformStep struct{}

func (transformStep) Lazy() []string { return []string{"expression"} }

func (transformStep) Validate(in map[string]any) error {
	if _, err := checkExpr(str(in, "expression")); err != nil {
		return fmt.Errorf("transform: %w", err)
	}
	return nil
}

func (transformStep) Run(ctx context.Context, in map[string]any) (Result, error) {
	v, err := evalExpr(str(in, "expression"), exprData(RunInfoFrom(ctx).Scope))
	if err != nil {
		return Result{}, err
	}
	return Result{Output: map[string]any{"result": v}}, nil
}

// runNested runs steps in order inside the current step attempt: each sees
// the run's scope plus extra and the output of the nested steps before it.
// They have no retries of their own (the enclosing step is retried whole)
// and cannot delay. It returns each step's output by id, and whether one
// stopped the run (a filter).
func runNested(ctx context.Context, steps []Step, extra map[string]any) (map[string]any, bool, error) {
	ri := RunInfoFrom(ctx)
	scope := make(map[string]any, len(ri.Scope)+len(extra))
	for k, v := range ri.Scope {
		scope[k] = v
	}
	for k, v := range extra {
		scope[k] = v
	}
	all := map[string]any{}
	prev, _ := ri.Scope["steps"].(map[string]any)
	for k, v := range prev {
		all[k] = v
	}
	scope["steps"] = all
	ri.Scope = scope
	ctx = WithRunInfo(ctx, ri)
	outs := map[string]any{}
	for _, s := range steps {
		typ, ok := ri.Registry.Get(s.Type)
		if !ok {
			return outs, false, Permanent(fmt.Errorf("unknown step type %q", s.Type))
		}
		in, err := Resolve(lazyOut(typ, s.Input), scope)
		if err != nil {
			return outs, false, Permanent(fmt.Errorf("%s: %w", s.ID, err))
		}
		res, err := typ.Run(ctx, mergeLazy(typ, in.(map[string]any), s.Input))
		if err != nil {
			return outs, false, fmt.Errorf("%s: %w", s.ID, err)
		}
		outs[s.ID] = res.Output
		all[s.ID] = map[string]any{"output": emptyIfNil(res.Output)}
		if res.Stop {
			return outs, true, nil
		}
	}
	return outs, false, nil
}

// lazyOut is in without the keys typ leaves unresolved; mergeLazy puts
// them back.
func lazyOut(typ StepType, in map[string]any) map[string]any {
	l, ok := typ.(Lazy)
	if !ok {
		return in
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	for _, k := range l.Lazy() {
		delete(out, k)
	}
	return out
}

func mergeLazy(typ StepType, resolved, raw map[string]any) map[string]any {
	if l, ok := typ.(Lazy); ok {
		for _, k := range l.Lazy() {
			if v, ok := raw[k]; ok {
				resolved[k] = v
			}
		}
	}
	return resolved
}

// stepList reads in[key] as steps.
func stepList(in map[string]any, key string) ([]Step, error) {
	raw, ok := in[key]
	if !ok || raw == nil {
		return nil, nil
	}
	b, _ := json.Marshal(raw)
	var l []Step
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("%s: not a list of steps: %w", key, err)
	}
	return l, nil
}

// branchStep input: condition (JSONata over {trigger, steps}), then and
// else (lists of steps; else may be left out). Output: matched and the
// outputs of the steps that ran, by id.
type branchStep struct{}

func (branchStep) Lazy() []string { return []string{"condition", "then", "else"} }

func (branchStep) Validate(in map[string]any) error {
	if err := checkCondition(in); err != nil {
		return fmt.Errorf("branch: %w", err)
	}
	if in["then"] == nil {
		return errors.New("branch: then is required")
	}
	return nil
}

func (branchStep) Run(ctx context.Context, in map[string]any) (Result, error) {
	ok, err := condition(ctx, in)
	if err != nil {
		return Result{}, err
	}
	key := "else"
	if ok {
		key = "then"
	}
	steps, err := stepList(in, key)
	if err != nil {
		return Result{}, Permanent(err)
	}
	outs, stop, err := runNested(ctx, steps, nil)
	return Result{Output: map[string]any{"matched": ok, "results": outs}, Stop: stop}, err
}

// forEachStep input: items (a list, usually a template) and steps, run
// once per item in order with {{item}} and {{index}}. At most MaxForEach
// items. Output: count and results (the outputs of each item's steps). A
// filter inside ends that item's steps, not the loop.
type forEachStep struct{}

func (forEachStep) Lazy() []string { return []string{"steps"} }

func (forEachStep) Validate(in map[string]any) error {
	if in["items"] == nil {
		return errors.New("for_each: items is required")
	}
	if in["steps"] == nil {
		return errors.New("for_each: steps is required")
	}
	return nil
}

func (forEachStep) Run(ctx context.Context, in map[string]any) (Result, error) {
	items, ok := in["items"].([]any)
	if !ok {
		return Result{}, Permanent(errors.New("for_each: items is not a list"))
	}
	if len(items) > MaxForEach {
		return Result{}, Permanent(fmt.Errorf("for_each: %d items, at most %d", len(items), MaxForEach))
	}
	steps, err := stepList(in, "steps")
	if err != nil {
		return Result{}, Permanent(err)
	}
	results := make([]any, 0, len(items))
	for i, item := range items {
		outs, _, err := runNested(ctx, steps, map[string]any{"item": item, "index": i})
		if err != nil {
			return Result{}, fmt.Errorf("item %d: %w", i, err)
		}
		results = append(results, outs)
	}
	return Result{Output: map[string]any{"count": len(items), "results": results}}, nil
}
