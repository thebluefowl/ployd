// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fastschema/qjs"
)

// JS limits: wall-clock time (QuickJS runs on one thread, so this is its
// CPU time) and the QuickJS heap.
const (
	jsTimeout    = 2 * time.Second
	jsMemory     = 32 << 20
	maxJSCodeLen = 32 << 10
)

// jsStep input: code, a function body that reads `input` (the step's
// input.input, or {}) and returns a JSON value; output is {"result": v}.
// QuickJS runs in wazero with no filesystem, network or host functions, so
// fetch and require do not exist. An error in the script is retried like
// any other (it may depend on a template), but a timeout is not.
func jsStep(ctx context.Context, in map[string]any) (Result, error) {
	code, _ := in["code"].(string)
	if code == "" {
		return Result{}, Permanent(errors.New("javascript: code is required"))
	}
	arg := in["input"]
	if arg == nil {
		arg = map[string]any{}
	}
	out, err := runJS(ctx, code, arg)
	if err != nil {
		return Result{}, err
	}
	return Result{Output: map[string]any{"result": out}}, nil
}

var jsWarm sync.Once

// warmJS compiles the QuickJS module once per process, outside any step's
// budget (qjs keeps the compiled module; wazero's compile is slow, most of
// all under -race).
func warmJS() {
	jsWarm.Do(func() {
		if rt, err := qjs.New(qjs.Option{CloseOnContextDone: true, CWD: os.TempDir(), Stdout: discard{}, Stderr: discard{}}); err == nil {
			rt.Close()
		}
	})
}

// runJS: the 2 s budget starts once the runtime is instantiated, so it
// covers the script and not WebAssembly start-up.
func runJS(ctx context.Context, code string, input any) (_ any, err error) {
	warmJS()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var timedOut atomic.Bool
	// An empty directory: the module mounts its working directory.
	dir, err := os.MkdirTemp("", "ployd-js-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("javascript: %v", r)
		}
		if timedOut.Load() {
			err = Permanent(fmt.Errorf("javascript: stopped after %s", jsTimeout))
		}
	}()
	rt, err := qjs.New(qjs.Option{Context: ctx, CloseOnContextDone: true, CWD: dir, MemoryLimit: jsMemory,
		MaxStackSize: 1 << 20, Stdout: discard{}, Stderr: discard{}})
	if err != nil {
		return nil, fmt.Errorf("javascript: %w", err)
	}
	defer rt.Close()
	timer := time.AfterFunc(jsTimeout, func() { timedOut.Store(true); cancel() })
	defer timer.Stop()
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, Permanent(err)
	}
	c := rt.Context()
	c.Global().SetPropertyStr("input", c.ParseJSON(string(raw)))
	v, err := c.Eval("step.js", qjs.Code("delete globalThis.std; delete globalThis.os; JSON.stringify((function(){\n"+code+"\n})())"))
	if err != nil {
		return nil, Permanent(fmt.Errorf("javascript: %w", err))
	}
	defer v.Free()
	s := v.String()
	if v.IsUndefined() || s == "undefined" {
		return nil, nil
	}
	var res any
	if err := json.Unmarshal([]byte(s), &res); err != nil {
		return nil, Permanent(fmt.Errorf("javascript: result is not JSON: %w", err))
	}
	return res, nil
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

type jsType struct{}

func (jsType) Validate(in map[string]any) error {
	code, _ := in["code"].(string)
	if code == "" || len(code) > maxJSCodeLen {
		return fmt.Errorf("javascript: code is required (at most %d bytes)", maxJSCodeLen)
	}
	return nil
}

func (jsType) Run(ctx context.Context, in map[string]any) (Result, error) { return jsStep(ctx, in) }

// Lazy: the script is code, not a template.
func (jsType) Lazy() []string { return []string{"code"} }
