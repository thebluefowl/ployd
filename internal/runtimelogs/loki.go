// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package runtimelogs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/websocket"

	"github.com/thebluefowl/ployd/internal/obsauth"
)

// Loki reads logs the collector pushed over OTLP. Loki turns the resource
// attributes ployd.team, .project, .environment and .release into the index
// labels ployd_team, ... (limits_config.otlp_config, hack/prereqs); the pod
// name and stream are structured metadata, which a query returns as labels.
type Loki struct {
	URL    string // base URL, no trailing slash
	Client *http.Client
	// Auth is sent with the live tail, a websocket Client does not carry
	// (WP-28); nil sends none.
	Auth *obsauth.Auth
}

// selector is the stream selector of a scope. Values are quoted, and the
// scope comes from the database, so a request cannot widen it.
func selector(s Scope) string {
	return fmt.Sprintf(`{ployd_team=%s,ployd_project=%s,ployd_environment=%s}`,
		strconv.Quote(s.Team), strconv.Quote(s.Project), strconv.Quote(s.Environment))
}

// logQL is the selector plus an optional literal line filter.
func logQL(s Scope, contains string) string {
	q := selector(s)
	if contains != "" {
		q += " |= " + strconv.Quote(contains)
	}
	return q
}

type lokiStream struct {
	Stream map[string]string `json:"stream"`
	Values [][]string        `json:"values"`
}

func (st lokiStream) lines() []Line {
	var out []Line
	for _, v := range st.Values {
		ns, err := strconv.ParseInt(v[0], 10, 64)
		if err != nil || len(v) < 2 {
			continue
		}
		out = append(out, Line{At: time.Unix(0, ns).UTC(), Pod: st.Stream["k8s_pod_name"],
			Stream: st.Stream["log_iostream"], Text: v[1]})
	}
	return out
}

// Query implements Source with GET /loki/api/v1/query_range.
func (l *Loki) Query(ctx context.Context, s Scope, p Params) ([]Line, bool, error) {
	dir := "backward"
	if p.Forward {
		dir = "forward"
	}
	v := url.Values{"query": {logQL(s, p.Contains)}, "limit": {strconv.Itoa(p.Limit)}, "direction": {dir},
		"start": {strconv.FormatInt(p.Start.UnixNano(), 10)}, "end": {strconv.FormatInt(p.End.UnixNano(), 10)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.URL+"/loki/api/v1/query_range?"+v.Encode(), nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := l.Client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, false, fmt.Errorf("loki answered %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var body struct {
		Data struct {
			Result []lokiStream `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, false, fmt.Errorf("loki reply: %w", err)
	}
	var out []Line
	for _, st := range body.Data.Result {
		out = append(out, st.lines()...)
	}
	// Streams come back separately; merge them into one order.
	sort.SliceStable(out, func(i, j int) bool {
		if p.Forward {
			return out[i].At.Before(out[j].At)
		}
		return out[i].At.After(out[j].At)
	})
	more := len(out) >= p.Limit
	if len(out) > p.Limit {
		out = out[:p.Limit]
	}
	return out, more, nil
}

// Tail implements Source with Loki's websocket GET /loki/api/v1/tail.
func (l *Loki) Tail(ctx context.Context, s Scope, since time.Time, contains string, emit func(Line) error) error {
	u, err := url.Parse(l.URL)
	if err != nil {
		return err
	}
	u.Scheme = map[string]string{"https": "wss"}[u.Scheme]
	if u.Scheme == "" {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/loki/api/v1/tail"
	u.RawQuery = url.Values{"query": {logQL(s, contains)},
		"start": {strconv.FormatInt(since.UnixNano(), 10)}}.Encode()
	cfg, err := websocket.NewConfig(u.String(), l.URL)
	if err != nil {
		return err
	}
	cfg.Header = l.Auth.Header()
	if l.Auth != nil {
		cfg.TlsConfig = l.Auth.TLS
	}
	conn, err := cfg.DialContext(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	go func() { <-ctx.Done(); _ = conn.Close() }()
	for {
		var msg struct {
			Streams []lokiStream `json:"streams"`
		}
		if err := websocket.JSON.Receive(conn, &msg); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		var lines []Line
		for _, st := range msg.Streams {
			lines = append(lines, st.lines()...)
		}
		sort.SliceStable(lines, func(i, j int) bool { return lines[i].At.Before(lines[j].At) })
		for _, ln := range lines {
			if err := emit(ln); err != nil {
				return err
			}
		}
	}
}
