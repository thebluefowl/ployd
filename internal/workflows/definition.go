// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workflows

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/thebluefowl/ployd/internal/jobs"
)

// Trigger types.
const (
	TriggerWebhook = "webhook"
	TriggerEvent   = "event"
	TriggerCron    = "cron"
	TriggerManual  = "manual"
)

// Limits.
const (
	MaxSteps       = 50
	DefaultRetries = 3 // "a failing step retries 3 times"
	MaxRetries     = 5
)

// Trigger says what starts a workflow. Only the fields of its Type apply.
type Trigger struct {
	Type string `json:"type"`
	// webhook: HMACSecret names a workflow secret; when set, a delivery
	// must carry the HMAC-SHA256 of its body (hex, optionally "sha256="
	// prefixed) in SignatureHeader (default X-Ployd-Signature).
	HMACSecret      string `json:"hmacSecret,omitempty"`
	SignatureHeader string `json:"signatureHeader,omitempty"`
	// event: Events are event types, exact or a "build.*" prefix; ProjectID
	// narrows to one project of the workflow's team.
	Events    []string `json:"events,omitempty"`
	ProjectID string   `json:"projectId,omitempty"`
	// cron: a five-field cron or macro (jobs.ValidateSchedule).
	Schedule string `json:"schedule,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
}

// Step is one step of a workflow. Input is the step type's input; string
// values may hold {{trigger.body.x}}, {{steps.<id>.output.x}} and
// {{secrets.NAME}} templates.
type Step struct {
	ID    string         `json:"id"`
	Type  string         `json:"type"`
	Input map[string]any `json:"input,omitempty"`
	// Retries is how many times a failed attempt is repeated (default 3).
	Retries *int `json:"retries,omitempty"`
}

// MaxAttempts is the first attempt plus its retries.
func (s Step) MaxAttempts() int {
	if s.Retries == nil {
		return DefaultRetries + 1
	}
	return *s.Retries + 1
}

// Definition is a workflow's trigger and ordered steps. The database keeps
// the trigger in workflows.trigger and {"steps": [...]} in workflows.graph.
type Definition struct {
	Trigger Trigger `json:"trigger"`
	Steps   []Step  `json:"steps"`
}

// Graph is the workflows.graph value of d.
func (d Definition) Graph() map[string]any { return toMap(map[string]any{"steps": d.Steps}) }

// TriggerMap is the workflows.trigger value of d.
func (d Definition) TriggerMap() map[string]any { return toMap(d.Trigger) }

// FromColumns rebuilds a definition from the workflows.graph and
// workflows.trigger values.
func FromColumns(graph, trigger map[string]any) (Definition, error) {
	var d Definition
	b, _ := json.Marshal(map[string]any{"trigger": trigger, "steps": graph["steps"]})
	if err := json.Unmarshal(b, &d); err != nil {
		return d, err
	}
	return d, nil
}

// Snapshot is the definition as stored on a run.
func (d Definition) Snapshot() map[string]any { return toMap(d) }

// ParseSnapshot reads a run's definition.
func ParseSnapshot(m map[string]any) (Definition, error) {
	var d Definition
	b, _ := json.Marshal(m)
	return d, json.Unmarshal(b, &d)
}

func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}

var (
	stepIDRE   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	secretRE   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	eventTypes = regexp.MustCompile(`^[a-z]+(\.[a-z_]+)*(\.\*)?$`)
)

// ValidSecretName reports whether name may name a workflow secret.
func ValidSecretName(name string) bool { return secretRE.MatchString(name) }

// Validate checks d against the step types in reg and the workflow's
// secret names: step ids, types, retries, template references (to the
// trigger, earlier steps and declared secrets) and the trigger's fields.
func (d Definition) Validate(reg *Registry, secrets []string) error {
	if len(d.Steps) == 0 {
		return errors.New("a workflow needs at least one step")
	}
	if len(d.Steps) > MaxSteps {
		return fmt.Errorf("at most %d steps", MaxSteps)
	}
	have := map[string]bool{}
	for _, s := range secrets {
		have[s] = true
	}
	switch t := d.Trigger; t.Type {
	case TriggerWebhook:
		if t.HMACSecret != "" && !have[t.HMACSecret] {
			return fmt.Errorf("trigger hmacSecret %q is not one of the workflow's secrets", t.HMACSecret)
		}
	case TriggerEvent:
		if len(t.Events) == 0 {
			return errors.New("an event trigger needs at least one event type")
		}
		for _, e := range t.Events {
			if !eventTypes.MatchString(e) {
				return fmt.Errorf("event type %q is not valid (e.g. deploy.succeeded or build.*)", e)
			}
		}
	case TriggerCron:
		if err := jobs.ValidateSchedule(t.Schedule, t.TimeZone); err != nil {
			return err
		}
	case TriggerManual:
	default:
		return fmt.Errorf("trigger type %q: use webhook, event, cron or manual", t.Type)
	}
	earlier := map[string]bool{}
	for i, s := range d.Steps {
		if !stepIDRE.MatchString(s.ID) {
			return fmt.Errorf("step %d: id must be lowercase letters, digits and underscores, starting with a letter", i+1)
		}
		if earlier[s.ID] {
			return fmt.Errorf("step id %q is used twice", s.ID)
		}
		if s.Retries != nil && (*s.Retries < 0 || *s.Retries > MaxRetries) {
			return fmt.Errorf("step %q: retries must be 0 to %d", s.ID, MaxRetries)
		}
		if err := validateStep(reg, s, have, earlier, false); err != nil {
			return err
		}
		earlier[s.ID] = true
	}
	return nil
}

// validateStep checks one step's type, input and template references;
// earlier holds the ids it may read. nested steps (inside a branch or
// for_each) may also read item and index, and are not themselves
// composite or delayed.
func validateStep(reg *Registry, s Step, have, earlier map[string]bool, nested bool) error {
	typ, ok := reg.Get(s.Type)
	if !ok {
		return fmt.Errorf("step %q: unknown type %q", s.ID, s.Type)
	}
	if nested && (s.Type == "delay" || s.Type == "branch" || s.Type == "for_each") {
		return fmt.Errorf("step %q: a %s step cannot be nested", s.ID, s.Type)
	}
	if v, ok := typ.(Validator); ok {
		if err := v.Validate(s.Input); err != nil {
			return fmt.Errorf("step %q: %w", s.ID, err)
		}
	}
	plain := lazyOut(typ, s.Input)
	check := func(in map[string]any, scope map[string]bool) error {
		for _, ref := range refs(in) {
			parts := strings.Split(ref, ".")
			switch {
			case parts[0] == "trigger":
			case parts[0] == "secrets" && len(parts) == 2 && have[parts[1]]:
			case parts[0] == "steps" && len(parts) >= 3 && parts[2] == "output" && scope[parts[1]]:
			case nested && (parts[0] == "item" || parts[0] == "index"):
			default:
				return fmt.Errorf("step %q: {{%s}} refers to nothing it can use (trigger.*, secrets.NAME or steps.<earlier id>.output.*)", s.ID, ref)
			}
		}
		return nil
	}
	if err := check(plain, earlier); err != nil {
		return err
	}
	for _, k := range nestedKeys {
		if _, ok := typ.(Lazy); !ok || s.Input[k] == nil {
			continue
		}
		inner, err := stepList(s.Input, k)
		if err != nil {
			return fmt.Errorf("step %q: %w", s.ID, err)
		}
		if len(inner) == 0 || len(inner) > MaxNestedSteps {
			return fmt.Errorf("step %q: %s needs 1 to %d steps", s.ID, k, MaxNestedSteps)
		}
		seen := map[string]bool{s.ID: true}
		for id := range earlier {
			seen[id] = true
		}
		for _, n := range inner {
			if !stepIDRE.MatchString(n.ID) || seen[n.ID] {
				return fmt.Errorf("step %q: nested step id %q is invalid or already used", s.ID, n.ID)
			}
			if err := validateStep(reg, n, have, seen, true); err != nil {
				return err
			}
			seen[n.ID] = true
		}
	}
	return nil
}
