// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package runtimelogs reads the runtime logs of one environment (WP-20 a):
// from Loki, where the OTel Collector DaemonSet ships them (observability
// lite, full, external), or from the Kubernetes API when there is no Loki
// (observability off). A Scope is built by the API from the database,
// never from the request, and is the only thing that selects which logs
// are read: callers pass free text, which is only ever a quoted line
// filter.
package runtimelogs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/thebluefowl/ployd/api/v1alpha1"
)

// Scope is the environment whose logs are read.
type Scope struct {
	Namespace, Team, Project, Environment string
}

// labels are the pod labels of the scope (shared contracts).
func (s Scope) labels() map[string]string {
	return map[string]string{
		v1alpha1.LabelManagedBy:   v1alpha1.ManagedByValue,
		v1alpha1.LabelTeam:        s.Team,
		v1alpha1.LabelProject:     s.Project,
		v1alpha1.LabelEnvironment: s.Environment,
	}
}

// Line is one log line.
type Line struct {
	At     time.Time
	Pod    string
	Stream string // stdout or stderr, when known
	Text   string
}

// Params of a query. Start and End are both set; End is exclusive.
type Params struct {
	Start, End time.Time
	Limit      int
	Forward    bool
	Contains   string
}

// Source reads the logs of a Scope.
type Source interface {
	// Query returns up to Limit lines, newest first unless Forward.
	// More reports that older (or, forward, newer) lines may remain.
	Query(ctx context.Context, s Scope, p Params) (lines []Line, more bool, err error)
	// Tail calls emit for every new line from since until ctx ends or emit
	// fails.
	Tail(ctx context.Context, s Scope, since time.Time, contains string, emit func(Line) error) error
}

// ErrUnavailable means no source is configured.
var ErrUnavailable = errors.New("runtimelogs: no log source")

// New returns the Loki source when the level is not off and a Loki URL is
// set, else the Kubernetes API source, else nil (outside a cluster).
func New(level, lokiURL string, kube kubernetes.Interface, hc *http.Client) Source {
	if level != "off" && lokiURL != "" {
		if hc == nil {
			hc = &http.Client{Timeout: 30 * time.Second}
		}
		return &Loki{URL: strings.TrimRight(lokiURL, "/"), Client: hc}
	}
	if kube == nil {
		return nil
	}
	return &Kube{Client: kube}
}
