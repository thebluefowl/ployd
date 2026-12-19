// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package alerting

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thebluefowl/ployd/internal/db"
)

// ReceiverPath is where Prometheus posts alerts (its alertmanager client
// appends /api/v2/alerts to the configured path prefix).
const ReceiverPath = "/api/v2/alerts"

// Receiver is the Alertmanager endpoint of the bundled Prometheus. Prometheus
// posts every firing alert about each minute, and a resolved one (with an
// end time in the past) for a while after it ends; the rule's firing_since
// column turns that into one alert.fired and one alert.resolved.
type Receiver struct {
	Store  *db.Store
	Notify *Notifier
	// Token is the bearer token Prometheus must send; ServeHTTP answers 401
	// to anything else, and to everything when it is empty.
	Token string
	Log   *slog.Logger
	Now   func() time.Time

	wg sync.WaitGroup
}

type postedAlert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
}

// Wait blocks until the notifications sent so far are done (tests).
func (rc *Receiver) Wait() { rc.wg.Wait() }

// ServeHTTP implements http.Handler for POST ReceiverPath.
func (rc *Receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rc.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+rc.Token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var alerts []postedAlert
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&alerts); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	now := time.Now
	if rc.Now != nil {
		now = rc.Now
	}
	for _, a := range alerts {
		id := a.Labels[RuleLabel]
		if id == "" {
			continue
		}
		resolved := !a.EndsAt.IsZero() && !a.EndsAt.After(now())
		if err := rc.handle(r.Context(), id, resolved, a, now()); err != nil {
			rc.Log.Error("alert receiver", "rule", id, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError) // Prometheus retries
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (rc *Receiver) handle(ctx context.Context, id string, resolved bool, a postedAlert, at time.Time) error {
	rule, changed, err := rc.Store.Alerts.SetFiring(ctx, id, !resolved, at)
	if err != nil || !changed {
		return err
	}
	env := ""
	if rule.EnvironmentID != nil {
		env = *rule.EnvironmentID
	}
	m := Message{Status: "firing", AlertRuleID: rule.ID, Name: rule.Name, Severity: rule.Severity, TeamID: rule.TeamID,
		EnvironmentID: env, At: at,
		Message: fmt.Sprintf("%s is %s %g", rule.Expression, map[string]string{"gt": "above", "lt": "below"}[rule.Op], deref(rule.Threshold))}
	if v, err := strconv.ParseFloat(a.Annotations["value"], 64); err == nil {
		m.Value = &v
		m.Message += " (now " + strconv.FormatFloat(v, 'g', 4, 64) + ")"
	}
	if rule.ProjectID != nil {
		m.ProjectID = *rule.ProjectID
	}
	ev := db.Event{Type: "alert.fired", TeamID: rule.TeamID, ProjectID: rule.ProjectID,
		Actor: db.EventActor{Type: "system", Name: "ployd-alerts"},
		Data:  map[string]any{"alertRuleId": rule.ID, "name": rule.Name, "severity": rule.Severity, "message": m.Message}}
	if env != "" {
		ev.EnvironmentID = &env
	}
	if m.Value != nil {
		ev.Data["value"] = *m.Value
	}
	if resolved {
		m.Status = "resolved"
		ev.Type = "alert.resolved"
		ev.Data = map[string]any{"alertRuleId": rule.ID, "name": rule.Name}
	}
	if _, err := rc.Store.Events.Insert(ctx, ev); err != nil {
		return err
	}
	chans, err := rc.Store.Alerts.ChannelsByIDs(ctx, rule.TeamID, rule.ChannelIDs)
	if err != nil {
		return err
	}
	// Notify after answering Prometheus, which gives up after 10 s.
	// shortcut: a failed delivery is logged, not retried; add a queue if
	// channels need guaranteed delivery.
	for _, c := range chans {
		rc.wg.Add(1)
		go func() {
			defer rc.wg.Done()
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if err := rc.Notify.Send(ctx, c, m); err != nil {
				rc.Log.Warn("alert notification failed", "rule", rule.ID, "channel", c.ID, "kind", c.Kind,
					"err", strings.ReplaceAll(err.Error(), c.Target, "<target>"))
			}
		}()
	}
	return nil
}

func deref(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}
