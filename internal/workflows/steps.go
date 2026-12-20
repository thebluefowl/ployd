// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thebluefowl/ployd/internal/alerting"
	"github.com/thebluefowl/ployd/internal/egress"
)

// Result is what a step returns.
type Result struct {
	// Output is stored (redacted) and read by later steps as
	// {{steps.<id>.output.<path>}}.
	Output map[string]any
	// Stop ends the run here as "filtered": the remaining steps do not run.
	Stop bool
	// Delay holds the next step back (at most MaxDelay).
	Delay time.Duration
}

// MaxDelay caps Result.Delay.
const MaxDelay = 24 * time.Hour

// StepType is what part (b)'s step library implements: Run gets the step's
// input with every template already resolved. A returned error is retried
// with backoff unless it is Permanent. Run must be safe to repeat: delivery
// is at least once.
type StepType interface {
	Run(ctx context.Context, in map[string]any) (Result, error)
}

// StepFunc adapts a function to StepType.
type StepFunc func(ctx context.Context, in map[string]any) (Result, error)

// Run implements StepType.
func (f StepFunc) Run(ctx context.Context, in map[string]any) (Result, error) { return f(ctx, in) }

type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// Permanent marks err as not worth retrying (bad input, a refused URL).
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}

// IsPermanent reports whether err was marked with Permanent.
func IsPermanent(err error) bool {
	var p permanent
	return errors.As(err, &p)
}

// Registry maps step type names to their implementations.
type Registry struct {
	mu sync.RWMutex
	m  map[string]StepType
}

// NewRegistry returns a registry with the steps that need nothing of the
// install: http and slack (through client, which must be an internal/egress
// client), filter, delay, transform, branch, for_each and javascript. Add
// email, github and ployd with Configure.
func NewRegistry(client *http.Client) *Registry {
	r := &Registry{m: map[string]StepType{}}
	r.Register("http", httpStep{client})
	r.Register("filter", filterStep{})
	r.Register("delay", StepFunc(delayStep))
	r.Register("transform", transformStep{})
	r.Register("branch", branchStep{})
	r.Register("for_each", forEachStep{})
	r.Register("javascript", jsType{})
	r.Configure(Integrations{Notifier: &alerting.Notifier{HTTP: client}})
	return r
}

// Register adds or replaces a step type.
func (r *Registry) Register(name string, s StepType) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[name] = s
}

// Get returns the step type called name.
func (r *Registry) Get(name string) (StepType, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.m[name]
	return s, ok
}

// Names lists the registered step types.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.m))
	for n := range r.m {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// maxResponseBytes bounds the response body an http step keeps.
const maxResponseBytes = 64 << 10

// httpStep input: url (required), method (default GET, POST with a body),
// headers (object of strings), body (a string, or any JSON value). Output:
// status and body (parsed when JSON). 5xx, 429 and network errors are
// retried; other statuses and a refused URL (internal/egress) are not.
type httpStep struct{ client *http.Client }

func (httpStep) Validate(in map[string]any) error {
	u := str(in, "url")
	if u == "" {
		return errors.New("http: url is required")
	}
	if !strings.Contains(u, "{{") && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return errors.New("http: url must start with http:// or https://")
	}
	switch m := strings.ToUpper(str(in, "method")); m {
	case "", "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD":
	default:
		return fmt.Errorf("http: method %q is not supported", m)
	}
	return nil
}

func (h httpStep) Run(ctx context.Context, in map[string]any) (Result, error) {
	u, _ := in["url"].(string)
	if u == "" {
		return Result{}, Permanent(errors.New("http: url is required"))
	}
	var body io.Reader
	hdr := http.Header{}
	method, _ := in["method"].(string)
	switch b := in["body"].(type) {
	case nil:
	case string:
		body = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		body = bytes.NewReader(raw)
		hdr.Set("Content-Type", "application/json")
	}
	if method == "" {
		method = http.MethodGet
		if body != nil {
			method = http.MethodPost
		}
	}
	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), u, body)
	if err != nil {
		return Result{}, Permanent(fmt.Errorf("http: %w", err))
	}
	req.Header = hdr
	if m, ok := in["headers"].(map[string]any); ok {
		for k, v := range m {
			req.Header.Set(k, fmt.Sprint(v))
		}
	}
	resp, err := h.client.Do(req)
	if err != nil {
		var denied *egress.DeniedError
		if errors.As(err, &denied) {
			return Result{}, Permanent(err)
		}
		return Result{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	var parsed any = string(raw)
	var j any
	if json.Unmarshal(raw, &j) == nil {
		parsed = j
	}
	res := Result{Output: map[string]any{"status": resp.StatusCode, "body": parsed}}
	switch {
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return res, fmt.Errorf("http: %s answered %d", req.URL.Host, resp.StatusCode)
	case resp.StatusCode >= 400:
		return res, Permanent(fmt.Errorf("http: %s answered %d", req.URL.Host, resp.StatusCode))
	}
	return res, nil
}

// filterStep input: condition, a JSONata expression over {trigger, steps}
// (e.g. trigger.body.status = "failed"), or left, op (eq, ne, contains, gt,
// lt, exists) and right. A false condition stops the run ("filtered");
// output is {"pass": bool}.
type filterStep struct{}

func (filterStep) Lazy() []string { return []string{"condition"} }

func (filterStep) Validate(in map[string]any) error {
	if in["condition"] != nil {
		if err := checkCondition(in); err != nil {
			return fmt.Errorf("filter: %w", err)
		}
	} else if err := need(in, "op"); err != nil {
		return fmt.Errorf("filter: condition, or left, op and right, is required")
	}
	return nil
}

func (filterStep) Run(ctx context.Context, in map[string]any) (Result, error) {
	var pass bool
	var err error
	if in["condition"] != nil {
		pass, err = condition(ctx, in)
	} else {
		pass, err = evalCondition(in["left"], fmt.Sprint(in["op"]), in["right"])
		err = Permanent(err)
	}
	if err != nil {
		return Result{}, err
	}
	return Result{Output: map[string]any{"pass": pass}, Stop: !pass}, nil
}

func evalCondition(left any, op string, right any) (bool, error) {
	switch op {
	case "eq":
		return fmt.Sprint(left) == fmt.Sprint(right), nil
	case "ne":
		return fmt.Sprint(left) != fmt.Sprint(right), nil
	case "contains":
		return strings.Contains(fmt.Sprint(left), fmt.Sprint(right)), nil
	case "exists":
		return left != nil && left != "", nil
	case "gt", "lt":
		l, err1 := strconv.ParseFloat(fmt.Sprint(left), 64)
		r, err2 := strconv.ParseFloat(fmt.Sprint(right), 64)
		if err1 != nil || err2 != nil {
			return false, fmt.Errorf("filter: %q needs numbers", op)
		}
		return (op == "gt" && l > r) || (op == "lt" && l < r), nil
	}
	return false, fmt.Errorf("filter: unknown op %q (eq, ne, contains, gt, lt, exists)", op)
}

// delayStep input: seconds. The next step starts that much later; no
// worker waits.
func delayStep(_ context.Context, in map[string]any) (Result, error) {
	s, err := strconv.ParseFloat(fmt.Sprint(in["seconds"]), 64)
	if err != nil || s < 0 {
		return Result{}, Permanent(errors.New("delay: seconds must be a number of 0 or more"))
	}
	return Result{Output: map[string]any{"seconds": s}, Delay: min(time.Duration(s*float64(time.Second)), MaxDelay)}, nil
}
