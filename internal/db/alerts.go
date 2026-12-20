// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"time"
)

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ListRulesByEnvironment lists an environment's rules, oldest first.
func (r *AlertRepo) ListRulesByEnvironment(ctx context.Context, environmentID string) ([]AlertRule, error) {
	return many[AlertRule](ctx, r.db, `SELECT `+colsOf[AlertRule]()+` FROM alert_rules WHERE environment_id = $1 ORDER BY id`,
		environmentID)
}

// RuleWithNamespace is a rule with its team namespace, which scopes the
// rule's container series.
type RuleWithNamespace struct {
	AlertRule
	Namespace string `db:"namespace"`
}

// EnabledRules lists the enabled rules of live environments, by id.
func (r *AlertRepo) EnabledRules(ctx context.Context) ([]RuleWithNamespace, error) {
	return many[RuleWithNamespace](ctx, r.db, `SELECT `+prefixed("a", colsOf[AlertRule]())+`, t.namespace
		FROM alert_rules a JOIN teams t ON t.id = a.team_id JOIN environments e ON e.id = a.environment_id
		WHERE a.enabled AND a.threshold IS NOT NULL AND e.state <> 'deleted' ORDER BY a.id`)
}

// UpdateRule writes a's editable fields.
func (r *AlertRepo) UpdateRule(ctx context.Context, a AlertRule) (AlertRule, error) {
	return one[AlertRule](ctx, r.db, `UPDATE alert_rules SET name = $2, expression = $3, threshold = $4, op = $5,
		for_seconds = $6, severity = $7, channel_ids = $8, enabled = $9, updated_at = now(),
		firing_since = CASE WHEN $9 THEN firing_since END
		WHERE id = $1 RETURNING `+colsOf[AlertRule](), a.ID, a.Name, a.Expression, a.Threshold, a.Op, a.ForSeconds,
		a.Severity, nonNil(a.ChannelIDs), a.Enabled)
}

// DeleteRule removes a rule.
func (r *AlertRepo) DeleteRule(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM alert_rules WHERE id = $1`, id)
}

// SetFiring moves a rule to firing (or back) and reports whether that
// changed it, so a repeated report from Prometheus is not a new alert.
func (r *AlertRepo) SetFiring(ctx context.Context, id string, firing bool, at time.Time) (AlertRule, bool, error) {
	rows, err := many[AlertRule](ctx, r.db, `UPDATE alert_rules SET firing_since = CASE WHEN $2 THEN $3::timestamptz END
		WHERE id = $1 AND enabled AND (firing_since IS NULL) = $2 RETURNING `+colsOf[AlertRule](), id, firing, at)
	if err != nil || len(rows) == 0 {
		return AlertRule{}, false, err
	}
	return rows[0], true, nil
}

// NotificationChannel is where alerts of a team are sent (WP-20 b). Target
// is plaintext in Go (an address list, or a URL) and sealed in the table; it
// is filled only by the methods that reveal it.
type NotificationChannel struct {
	ID        string    `db:"id"`
	TeamID    string    `db:"team_id"`
	Name      string    `db:"name"`
	Kind      string    `db:"kind"`
	CreatedBy *string   `db:"created_by"`
	CreatedAt time.Time `db:"created_at"`
	Target    string    `db:"-"`
}

func channelAAD(id string) string { return "notification_channels.target:" + id }

type sealedChannel struct {
	NotificationChannel
	Sealed []byte `db:"target"`
}

const channelCols = `id, team_id, name, kind, created_by, created_at`

func (r *AlertRepo) openChannel(ctx context.Context, s sealedChannel) (NotificationChannel, error) {
	c := s.NotificationChannel
	var err error
	c.Target, err = r.open(ctx, s.Sealed, channelAAD(c.ID))
	return c, err
}

// CreateChannel inserts c with its plaintext Target.
func (r *AlertRepo) CreateChannel(ctx context.Context, c NotificationChannel) (NotificationChannel, error) {
	c.ID = idOr(c.ID, PrefixChannel)
	sealed, err := r.seal(ctx, c.Target, channelAAD(c.ID))
	if err != nil {
		return NotificationChannel{}, err
	}
	out, err := one[NotificationChannel](ctx, r.db, `INSERT INTO notification_channels (id, team_id, name, kind, target, created_by)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+channelCols, c.ID, c.TeamID, c.Name, c.Kind, sealed, c.CreatedBy)
	out.Target = c.Target
	return out, err
}

// GetChannel returns a channel with its target.
func (r *AlertRepo) GetChannel(ctx context.Context, id string) (NotificationChannel, error) {
	s, err := one[sealedChannel](ctx, r.db, `SELECT `+channelCols+`, target FROM notification_channels WHERE id = $1`, id)
	if err != nil {
		return NotificationChannel{}, err
	}
	return r.openChannel(ctx, s)
}

// ListChannels lists a team's channels with their targets, by name.
func (r *AlertRepo) ListChannels(ctx context.Context, teamID string) ([]NotificationChannel, error) {
	rows, err := many[sealedChannel](ctx, r.db, `SELECT `+channelCols+`, target FROM notification_channels
		WHERE team_id = $1 ORDER BY name`, teamID)
	if err != nil {
		return nil, err
	}
	out := make([]NotificationChannel, 0, len(rows))
	for _, s := range rows {
		c, err := r.openChannel(ctx, s)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// ChannelsByIDs returns the team's channels among ids, with their targets.
func (r *AlertRepo) ChannelsByIDs(ctx context.Context, teamID string, ids []string) ([]NotificationChannel, error) {
	rows, err := many[sealedChannel](ctx, r.db, `SELECT `+channelCols+`, target FROM notification_channels
		WHERE team_id = $1 AND id = ANY($2) ORDER BY name`, teamID, nonNil(ids))
	if err != nil {
		return nil, err
	}
	out := make([]NotificationChannel, 0, len(rows))
	for _, s := range rows {
		c, err := r.openChannel(ctx, s)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// DeleteChannel removes a channel and takes it out of the rules that use it.
func (r *AlertRepo) DeleteChannel(ctx context.Context, id string) error {
	if _, err := r.db.Exec(ctx, `UPDATE alert_rules SET channel_ids = array_remove(channel_ids, $1::text) WHERE $1::text = ANY(channel_ids)`, id); err != nil {
		return mapErr(err)
	}
	return execOne(ctx, r.db, `DELETE FROM notification_channels WHERE id = $1`, id)
}

// GetChannelMeta returns a channel without its target.
func (r *AlertRepo) GetChannelMeta(ctx context.Context, id string) (NotificationChannel, error) {
	return one[NotificationChannel](ctx, r.db, `SELECT `+channelCols+` FROM notification_channels WHERE id = $1`, id)
}
