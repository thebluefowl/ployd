// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package previews is the preview lifecycle (WP-12): preview hostnames,
// the install-wide cap on awake server-app previews, waking, sleeping,
// deleting, the idle and inactivity sweep, edge traffic, the signer of
// preview access tokens and share links, and the GitHub notifier
// (Deployments, one PR comment kept up to date, the final commit status).
//
// The cap counts preview environments that are awake (asleep = false) and
// whose current release is a node-server; SPA previews never count. Every
// decision that can change that count takes one advisory lock in the same
// transaction (ployd-api's Wake RPC and wakeEnvironment, ployd-build when a
// preview release is published), so the count never goes over the cap.
// When the cap is full, previewWhenFull decides: sleep_lru puts the least
// recently used idle preview to sleep to make room, queue answers queued
// and the oldest queued preview is woken when a slot frees up.
//
// Everything is Postgres plus an outbox row; the operator does the scaling.
package previews

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/db"
)

// Defaults (PloydConfig).
const (
	DefaultMax         = 10
	DefaultIdleMinutes = 15
	WhenFullSleepLRU   = "sleep_lru"
	WhenFullQueue      = "queue"
	// InactiveAfter is how long after its last push a preview is deleted.
	InactiveAfter = 14 * 24 * time.Hour
	// MinIdle is how long a preview must have had no request before
	// sleep_lru may evict it (the edge reports traffic every 10 s).
	MinIdle = 30 * time.Second
)

// Settings are the install's preview settings.
type Settings struct {
	Max         int    // maxPreviews: awake server-app previews install-wide
	IdleMinutes int    // previewIdleMinutes
	WhenFull    string // previewWhenFull: sleep_lru or queue
}

// DefaultSettings are the PloydConfig defaults.
func DefaultSettings() Settings {
	return Settings{Max: DefaultMax, IdleMinutes: DefaultIdleMinutes, WhenFull: WhenFullSleepLRU}
}

func (s Settings) norm() Settings {
	if s.Max < 0 {
		s.Max = 0
	}
	if s.IdleMinutes < 1 {
		s.IdleMinutes = DefaultIdleMinutes
	}
	if s.WhenFull != WhenFullQueue {
		s.WhenFull = WhenFullSleepLRU
	}
	return s
}

// maxLabel is the longest DNS label.
const maxLabel = 63

// PRHostname is a pull request preview's hostname:
// <project>-pr-<n>.<domain>.
func PRHostname(projectSlug string, pr int, domain string) string {
	return label(projectSlug+"-pr-"+strconv.Itoa(pr)) + "." + domain
}

// BranchHostname is a branch preview's hostname:
// <project>-<branch-slug>.<domain>.
func BranchHostname(projectSlug, branch, domain string) string {
	return label(projectSlug+"-"+BranchSlug(branch)) + "." + domain
}

// BranchSlug turns a branch name into a hostname-safe piece: lower case,
// runs of anything but letters and digits become one dash.
func BranchSlug(branch string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(branch) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "branch"
	}
	return s
}

// label keeps a hostname label within 63 characters: a longer one is cut
// and ends with a short hash of the whole, so two long names stay apart.
func label(s string) string {
	s = strings.Trim(s, "-")
	if len(s) <= maxLabel {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return strings.TrimRight(s[:maxLabel-7], "-") + "-" + hex.EncodeToString(sum[:])[:6]
}

// uniqueHostname is host (<label>.<domain>) with a short hash of the project
// ID added to its label.
func uniqueHostname(host, projectID string) string {
	lbl, domain, _ := strings.Cut(host, ".")
	sum := sha256.Sum256([]byte(projectID))
	return label(lbl+"-"+hex.EncodeToString(sum[:])[:6]) + "." + domain
}

// SettingsFromDB reads the preview settings from install_settings (for
// processes without the PloydConfig, such as ployd-build); defaults when
// unset.
func SettingsFromDB(ctx context.Context, store *db.Store) Settings {
	st, err := store.Settings.Get(ctx)
	if err != nil {
		return DefaultSettings()
	}
	return Settings{Max: st.MaxPreviews, IdleMinutes: st.PreviewIdleMinutes, WhenFull: st.PreviewWhenFull}.norm()
}
