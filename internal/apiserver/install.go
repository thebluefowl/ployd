// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thebluefowl/ployd/api/v1alpha1"
	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/teamquota"
)

// InstallInfo is the install-wide configuration held in the PloydConfig
// CR named "ployd" (its spec is the single source of the main domain and
// the platform admins).
type InstallInfo struct {
	PlatformAdmins     []string
	MainDomain         string
	PreviewDomain      string
	MaxPreviews        int
	PreviewIdleMinutes int
	PreviewWhenFull    string
	// TeamQuota is every team namespace's default quota (WP-18 d); nil:
	// the built-in one (internal/teamquota).
	TeamQuota *v1alpha1.TeamQuotaSpec
	// Retention of history; nil: the built-in one.
	Retention *v1alpha1.RetentionSpec
	// ExternalStores are the External Secrets Operator stores teams may
	// reference from env vars (WP-28). Like PlatformAdmins, no API writes it.
	ExternalStores []string
}

// IsPlatformAdmin reports whether a user with this email or GitHub login
// is listed in PlatformAdmins (case-insensitive).
func (i InstallInfo) IsPlatformAdmin(email, login string) bool {
	for _, a := range i.PlatformAdmins {
		if (email != "" && strings.EqualFold(a, email)) || (login != "" && strings.EqualFold(a, login)) {
			return true
		}
	}
	return false
}

// InstallConfig reads and writes the PloydConfig spec.
type InstallConfig interface {
	Get(ctx context.Context) (InstallInfo, error)
	// Update writes every field but PlatformAdmins, which no API writes.
	Update(ctx context.Context, info InstallInfo) error
}

// StaticInstall is an InstallConfig held in memory: for tests and for
// running outside Kubernetes.
type StaticInstall struct {
	mu   sync.Mutex
	info InstallInfo
}

// NewStaticInstall returns a StaticInstall holding info.
func NewStaticInstall(info InstallInfo) *StaticInstall {
	if info.MaxPreviews == 0 {
		info.MaxPreviews = 10
	}
	if info.PreviewIdleMinutes == 0 {
		info.PreviewIdleMinutes = 15
	}
	if info.PreviewWhenFull == "" {
		info.PreviewWhenFull = "sleep_lru"
	}
	return &StaticInstall{info: info}
}

// Get returns the held config.
func (s *StaticInstall) Get(context.Context) (InstallInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.info
	i.PlatformAdmins, i.ExternalStores = slices.Clone(i.PlatformAdmins), slices.Clone(i.ExternalStores)
	i.TeamQuota, i.Retention = cloneQuota(i.TeamQuota), cloneRetention(i.Retention)
	return i, nil
}

// Update replaces everything but PlatformAdmins.
func (s *StaticInstall) Update(_ context.Context, info InstallInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	info.PlatformAdmins, info.ExternalStores = s.info.PlatformAdmins, s.info.ExternalStores
	info.TeamQuota, info.Retention = cloneQuota(info.TeamQuota), cloneRetention(info.Retention)
	s.info = info
	return nil
}

// KubeInstall reads the PloydConfig CR "ployd" through the Kubernetes
// API, cached for TTL (default 10 s, at most MaxInstallTTL: a change to
// spec.platformAdmins made with kubectl or helm takes effect within it).
type KubeInstall struct {
	Client client.Client
	TTL    time.Duration

	mu      sync.Mutex
	cached  InstallInfo
	fetched time.Time
}

// PloydConfigName is the name of the one PloydConfig.
const PloydConfigName = "ployd"

// MaxInstallTTL bounds KubeInstall.TTL: editing the PloydConfig's
// platformAdmins list takes effect within 30 s (WP-18).
const MaxInstallTTL = 30 * time.Second

func (k *KubeInstall) ttl() time.Duration {
	if k.TTL <= 0 {
		return 10 * time.Second
	}
	return min(k.TTL, MaxInstallTTL)
}

// CacheTTL is how long a read of the PloydConfig is reused: TTL, at most
// MaxInstallTTL.
func (k *KubeInstall) CacheTTL() time.Duration { return k.ttl() }

// Get returns the cached spec, refreshed after TTL.
func (k *KubeInstall) Get(ctx context.Context) (InstallInfo, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.fetched.IsZero() && time.Since(k.fetched) < k.ttl() {
		return k.cached, nil
	}
	var pc v1alpha1.PloydConfig
	if err := k.Client.Get(ctx, types.NamespacedName{Name: PloydConfigName}, &pc); err != nil {
		if !k.fetched.IsZero() {
			return k.cached, nil // serve the last good copy while the API server is away
		}
		return InstallInfo{}, fmt.Errorf("read PloydConfig %s: %w", PloydConfigName, err)
	}
	k.cached = InstallInfo{
		PlatformAdmins: slices.Clone(pc.Spec.PlatformAdmins), MainDomain: pc.Spec.MainDomain,
		PreviewDomain: pc.Spec.PreviewDomain, MaxPreviews: int(pc.Spec.MaxPreviews),
		PreviewIdleMinutes: int(pc.Spec.PreviewIdleMinutes), PreviewWhenFull: pc.Spec.PreviewWhenFull,
		TeamQuota: cloneQuota(pc.Spec.TeamQuota), Retention: cloneRetention(pc.Spec.Retention),
	}
	if es := pc.Spec.ExternalSecrets; es != nil {
		for _, st := range es.AllowedStores {
			k.cached.ExternalStores = append(k.cached.ExternalStores, st.Name)
		}
	}
	k.fetched = time.Now()
	return k.cached, nil
}

// Update patches the PloydConfig spec (never platformAdmins).
func (k *KubeInstall) Update(ctx context.Context, info InstallInfo) error {
	var pc v1alpha1.PloydConfig
	if err := k.Client.Get(ctx, types.NamespacedName{Name: PloydConfigName}, &pc); err != nil {
		return err
	}
	base := pc.DeepCopy()
	pc.Spec.MainDomain = info.MainDomain
	pc.Spec.PreviewDomain = info.PreviewDomain
	pc.Spec.MaxPreviews = int32(info.MaxPreviews)               //nolint:gosec // validated 0..10000 by the handler
	pc.Spec.PreviewIdleMinutes = int32(info.PreviewIdleMinutes) //nolint:gosec // validated 1..10080 by the handler
	pc.Spec.PreviewWhenFull = info.PreviewWhenFull
	pc.Spec.TeamQuota, pc.Spec.Retention = cloneQuota(info.TeamQuota), cloneRetention(info.Retention)
	if err := k.Client.Patch(ctx, &pc, client.MergeFrom(base)); err != nil {
		return err
	}
	k.mu.Lock()
	k.fetched = time.Time{}
	k.mu.Unlock()
	return nil
}

// --- handlers ---

func (s *Server) installSettings(r *http.Request) (apiv1.InstallSettings, error) {
	info, err := s.cfg.Install.Get(r.Context())
	if err != nil {
		return apiv1.InstallSettings{}, err
	}
	st, err := s.store.Settings.Get(r.Context())
	if err != nil {
		return apiv1.InstallSettings{}, err
	}
	out := apiv1.InstallSettings{
		MaxPreviews:        info.MaxPreviews,
		PreviewIdleMinutes: info.PreviewIdleMinutes,
	}
	// Who may sign in and who administers the install is for platform
	// admins; the spec requires both fields, so others get them empty.
	admin := false
	if c, ok := CallerFrom(r.Context()); ok {
		admin = c.PlatformAdmin
	}
	if admin {
		out.SignIn = signInToAPI(st.SignIn)
	}
	if info.MainDomain != "" {
		out.MainDomain = new(info.MainDomain)
	}
	if info.PreviewDomain != "" {
		out.PreviewDomain = new(info.PreviewDomain)
	}
	if info.PreviewWhenFull != "" {
		out.PreviewWhenFull = new(apiv1.InstallSettingsPreviewWhenFull(info.PreviewWhenFull))
	}
	if admin {
		out.PlatformAdmins = new(nonNil(slices.Clone(info.PlatformAdmins)))
	} else {
		out.PlatformAdmins = new([]string{})
	}
	out.ExternalSecretStores = new(nonNil(slices.Clone(info.ExternalStores)))
	out.TeamQuota = new(quotaToAPI(teamquota.Effective(info.TeamQuota, v1alpha1.TeamQuotaSpec{})))
	out.Retention = new(retentionToAPI(teamquota.EffectiveRetention(info.Retention)))
	app := &struct {
		InstallUrl *string `json:"installUrl,omitempty"`
		Slug       *string `json:"slug,omitempty"`
	}{}
	if slug, url, err := s.gh.App(r.Context()); err == nil {
		app.Slug, app.InstallUrl = new(slug), new(url)
	}
	out.GithubApp = app
	return out, nil
}

// GetInstallSettings implements GET /install.
func (s *Server) GetInstallSettings(w http.ResponseWriter, r *http.Request) {
	out, err := s.installSettings(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// UpdateInstallSettings implements PATCH /install (platform admins).
func (s *Server) UpdateInstallSettings(w http.ResponseWriter, r *http.Request) {
	var in apiv1.UpdateInstallSettingsJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	ctx := r.Context()
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if in.MainDomain != nil {
		info.MainDomain = strings.ToLower(*in.MainDomain)
	}
	if in.PreviewDomain != nil {
		info.PreviewDomain = strings.ToLower(*in.PreviewDomain)
	}
	if in.MaxPreviews != nil {
		if *in.MaxPreviews < 0 || *in.MaxPreviews > 10000 {
			s.fail(w, r, errBadRequest("maxPreviews must be 0..10000"))
			return
		}
		info.MaxPreviews = *in.MaxPreviews
	}
	if in.PreviewIdleMinutes != nil {
		if *in.PreviewIdleMinutes < 1 || *in.PreviewIdleMinutes > 10080 {
			s.fail(w, r, errBadRequest("previewIdleMinutes must be 1..10080"))
			return
		}
		info.PreviewIdleMinutes = *in.PreviewIdleMinutes
	}
	if in.PreviewWhenFull != nil {
		info.PreviewWhenFull = string(*in.PreviewWhenFull)
	}
	if in.TeamQuota != nil {
		over := quotaFromAPI(*in.TeamQuota)
		if err := teamquota.Validate(over); err != nil {
			s.fail(w, r, errBadRequest("teamQuota: "+err.Error()))
			return
		}
		base := v1alpha1.TeamQuotaSpec{}
		if info.TeamQuota != nil {
			base = *info.TeamQuota
		}
		info.TeamQuota = new(teamquota.Merge(base, over))
	}
	if in.Retention != nil {
		over := retentionFromAPI(*in.Retention)
		if err := teamquota.ValidateRetention(over); err != nil {
			s.fail(w, r, errBadRequest("retention: "+err.Error()))
			return
		}
		base := v1alpha1.RetentionSpec{}
		if info.Retention != nil {
			base = *info.Retention
		}
		info.Retention = new(teamquota.MergeRetention(base, over))
	}
	for _, d := range []string{info.MainDomain, info.PreviewDomain} {
		if d != "" && !hostnameRE.MatchString(d) {
			s.fail(w, r, errBadRequest("invalid domain "+d))
			return
		}
	}
	// install_settings mirrors the PloydConfig spec (and holds the sign-in
	// rules); keep it current on every change, not only sign-in ones.
	st, err := s.store.Settings.Get(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if in.SignIn != nil {
		st.SignIn = signInFromAPI(*in.SignIn)
	}
	st.MainDomain, st.PreviewDomain = optString(info.MainDomain), optString(info.PreviewDomain)
	st.MaxPreviews, st.PreviewIdleMinutes, st.PreviewWhenFull = info.MaxPreviews, info.PreviewIdleMinutes, info.PreviewWhenFull
	if _, err := s.store.Settings.Put(ctx, st); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.cfg.Install.Update(ctx, info); err != nil {
		s.fail(w, r, err)
		return
	}
	c, _ := CallerFrom(ctx)
	s.audit(ctx, s.store.Repos, c, "", "install.update", "install", "ployd", nil)
	s.GetInstallSettings(w, r)
}

func signInToAPI(r db.SignInRules) apiv1.SignInRules {
	out := apiv1.SignInRules{}
	if len(r.GithubOrganizations) > 0 {
		out.GithubOrganizations = new(slices.Clone(r.GithubOrganizations))
	}
	if len(r.OIDCGroups) > 0 {
		out.OidcGroups = new(slices.Clone(r.OIDCGroups))
	}
	if len(r.InvitedEmails) > 0 {
		e := make([]openapiEmail, len(r.InvitedEmails))
		for i, v := range r.InvitedEmails {
			e[i] = openapiEmail(v)
		}
		out.InvitedEmails = &e
	}
	return out
}

func signInFromAPI(r apiv1.SignInRules) db.SignInRules {
	var out db.SignInRules
	if r.GithubOrganizations != nil {
		out.GithubOrganizations = slices.Clone(*r.GithubOrganizations)
	}
	if r.OidcGroups != nil {
		out.OIDCGroups = slices.Clone(*r.OidcGroups)
	}
	if r.InvitedEmails != nil {
		for _, e := range *r.InvitedEmails {
			out.InvitedEmails = append(out.InvitedEmails, strings.ToLower(string(e)))
		}
	}
	return out
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
