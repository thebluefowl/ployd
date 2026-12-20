// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/alerting"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// Projector writes Postgres rows into CRs. Postgres is the source of
// truth: every Apply* reads the row and server-side applies the CR built
// from it with forced ownership, so a field edited by hand is put back,
// and deletes the CR when the row is gone. An object carrying the
// ployd.dev/paused annotation is left alone.
//
// The outbox reconciler calls it for each outbox row, the controllers call
// it for every CR event (that is how hand edits are reverted), and the full
// resync calls it for everything.
type Projector struct {
	Client client.Client
	Store  *Store
	// Network, when set, is applied to every team namespace.
	Network *workload.NetworkRules
	// AlertRules is where the Prometheus rule file goes (WP-20 b); the zero
	// value turns it off.
	AlertRules AlertRulesConfig
	// Runs starts a command job's "run now" (outbox kind "job_run",
	// CommandJobs.ApplyRun); nil drops those rows.
	Runs func(ctx context.Context, runID string) error

	teams teamMemo // what was last applied per team (teamns.go)
}

// Apply projects one outbox kind ("team", "project", "environment",
// "release", "job", "domain") or starts a command job run ("job_run").
// An unknown kind is an error the caller logs and drops.
func (p *Projector) Apply(ctx context.Context, kind, id string) error {
	switch kind {
	case "team":
		return p.ApplyTeam(ctx, id)
	case "project":
		return p.ApplyProject(ctx, id)
	case "environment":
		return p.ApplyEnvironment(ctx, id)
	case "release":
		return p.ApplyRelease(ctx, id)
	case "job":
		return p.ApplyJob(ctx, id)
	case "domain":
		return p.ApplyDomain(ctx, id)
	case alerting.OutboxKind:
		return p.ApplyAlertRules(ctx)
	case jobs.OutboxJobRun:
		if p.Runs != nil {
			return p.Runs(ctx, id)
		}
	}
	return fmt.Errorf("%w: %q", errUnknownKind, kind)
}

var errUnknownKind = errors.New("unknown outbox kind")

// ApplyProject projects a project (and its team namespace).
func (p *Projector) ApplyProject(ctx context.Context, id string) error {
	row, err := p.Store.Project(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return p.deleteAll(ctx, &v1alpha1.ProjectList{}, v1alpha1.LabelProject, id)
	}
	if err != nil {
		return err
	}
	_, err = p.applyProject(ctx, row)
	return err
}

func (p *Projector) applyProject(ctx context.Context, row ProjectRow) (*v1alpha1.Project, error) {
	if err := p.ensureNamespace(ctx, row); err != nil {
		return nil, err
	}
	want := &v1alpha1.Project{
		ObjectMeta: metav1.ObjectMeta{Namespace: row.Namespace, Name: row.Slug,
			Labels: labels(row.TeamID, row.ID, "", "")},
		Spec: v1alpha1.ProjectSpec{
			ID: row.ID, TeamID: row.TeamID, DisplayName: row.Name,
			Repo:             v1alpha1.RepoRef{Owner: row.RepoOwner, Name: row.RepoName, InstallationID: row.RepoInstallationID},
			ProductionBranch: row.ProductionBranch, RootDirectory: row.RootDirectory,
			Preview:          v1alpha1.PreviewPolicy{Mode: v1alpha1.PreviewMode(row.PreviewMode), Branch: deref(row.PreviewBranch)},
			AutoDeployPaused: row.AutoDeployPaused, RuntimeMemoryMiB: row.RuntimeMemoryMiB,
		},
	}
	return want, p.apply(ctx, want, nil)
}

// ensureNamespace makes sure the team's namespace, ployd-t-<team-slug>,
// exists with its quota, PodSecurity labels and NetworkPolicies
// (teamns.go) before the project's CRs go into it.
func (p *Projector) ensureNamespace(ctx context.Context, row ProjectRow) error {
	return p.ensureTeam(ctx, row.TeamID)
}

// ApplyEnvironment projects an environment (and its project).
func (p *Projector) ApplyEnvironment(ctx context.Context, id string) error {
	env, err := p.Store.Environment(ctx, id)
	if errors.Is(err, ErrNotFound) || (err == nil && env.State == "deleted") {
		return p.deleteAll(ctx, &v1alpha1.EnvironmentList{}, v1alpha1.LabelEnvironment, id)
	}
	if err != nil {
		return err
	}
	prj, err := p.Store.Project(ctx, env.ProjectID)
	if err != nil {
		return err
	}
	owner, err := p.applyProject(ctx, prj)
	if err != nil {
		return err
	}
	_, err = p.applyEnvironment(ctx, prj, env, owner)
	return err
}

func (p *Projector) applyEnvironment(ctx context.Context, prj ProjectRow, env EnvironmentRow, owner *v1alpha1.Project) (*v1alpha1.Environment, error) {
	spec := v1alpha1.EnvironmentSpec{
		ID: env.ID, ProjectRef: v1alpha1.ObjectRef{Name: prj.Slug}, Kind: v1alpha1.EnvironmentKind(env.Kind),
		Hostnames: append([]string{env.Hostname}, env.Domains...),
		Protected: prj.ProtectPreviews,
	}
	if env.Kind == string(v1alpha1.EnvironmentProduction) {
		spec.Protected = prj.ProtectProduction
	}
	if env.RefBranch != nil {
		spec.Ref.Branch = *env.RefBranch
	}
	if env.RefPR != nil {
		spec.Ref.PullRequest = *env.RefPR
	}
	// Only previews sleep; production never does.
	spec.Asleep = env.Asleep && env.Kind == string(v1alpha1.EnvironmentPreview)
	if deref(prj.Database) == "sqlite" {
		spec.Database = "sqlite"
		if env.DBRestoreTo != nil && !env.DBRestoreApplied {
			t := metav1.NewTime(env.DBRestoreTo.UTC())
			spec.DatabaseRestoreTo = &t
		}
		if env.Kind == string(v1alpha1.EnvironmentPreview) && prj.DatabaseSeedPreviews {
			id, err := p.Store.ProductionEnvironmentID(ctx, prj.ID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			spec.DatabaseSeedFrom = id
		}
	}
	if env.CurrentReleaseID != nil {
		spec.ReleaseRef = &v1alpha1.ObjectRef{Name: CRName(*env.CurrentReleaseID)}
	}
	want := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Namespace: prj.Namespace, Name: CRName(env.ID),
			Labels: labels(prj.TeamID, prj.ID, env.ID, "")},
		Spec: spec,
	}
	return want, p.apply(ctx, want, owner)
}

// ApplyRelease projects a release (and its environment and project). A
// pruned release has no CR.
func (p *Projector) ApplyRelease(ctx context.Context, id string) error {
	rel, err := p.Store.Release(ctx, id)
	if errors.Is(err, ErrNotFound) || (err == nil && rel.PrunedAt != nil) {
		return p.deleteAll(ctx, &v1alpha1.ReleaseList{}, v1alpha1.LabelRelease, id)
	}
	if err != nil {
		return err
	}
	env, err := p.Store.Environment(ctx, rel.EnvironmentID)
	if err != nil {
		return err
	}
	prj, err := p.Store.Project(ctx, env.ProjectID)
	if err != nil {
		return err
	}
	owner, err := p.applyProject(ctx, prj)
	if err != nil {
		return err
	}
	envCR, err := p.applyEnvironment(ctx, prj, env, owner)
	if err != nil {
		return err
	}
	want, err := releaseCR(prj, env, rel)
	if err != nil {
		return err
	}
	err = p.apply(ctx, want, envCR)
	if apierrors.IsInvalid(err) {
		// The spec is immutable (CEL); one that differs from Postgres can
		// only be fixed by recreating the CR.
		if derr := p.Client.Delete(ctx, &v1alpha1.Release{ObjectMeta: want.ObjectMeta}); client.IgnoreNotFound(derr) != nil {
			return derr
		}
		want.ResourceVersion = ""
		err = p.apply(ctx, want, envCR)
	}
	return err
}

func releaseCR(prj ProjectRow, env EnvironmentRow, rel ReleaseRow) (*v1alpha1.Release, error) {
	spec := v1alpha1.ReleaseSpec{
		ID: rel.ID, ProjectRef: v1alpha1.ObjectRef{Name: prj.Slug}, EnvironmentRef: v1alpha1.ObjectRef{Name: CRName(env.ID)},
		BuildID: deref(rel.BuildID), CommitSHA: deref(rel.CommitSHA), Source: v1alpha1.ReleaseSource(rel.Source),
		EnvSnapshotHash: deref(rel.EnvSnapshotHash),
		Workload:        v1alpha1.Workload{Type: v1alpha1.WorkloadType(rel.Workload)},
	}
	switch spec.Workload.Type {
	case v1alpha1.WorkloadSPA:
		spec.Workload.SPA = &v1alpha1.SPAWorkload{ManifestKey: ManifestKey(rel.ID)}
	case v1alpha1.WorkloadNodeServer:
		spec.Workload.NodeServer = nodeServerSpec(prj, rel)
	case v1alpha1.WorkloadWorker:
		ns := nodeServerSpec(prj, rel)
		w := &v1alpha1.WorkerWorkload{Image: ns.Image, Command: ns.Command, TerminationGracePeriodSeconds: ns.TerminationGracePeriodSeconds}
		if n, ok := number(rel.ResolvedConfig, "worker", "replicas"); ok && n > 0 && n <= 1000 {
			w.Replicas = int32(n)
		}
		spec.Workload.Worker = w
	case v1alpha1.WorkloadImage:
		ns := nodeServerSpec(prj, rel)
		spec.Workload.Image = &v1alpha1.ImageWorkload{Image: ns.Image, Command: ns.Command, Port: ns.Port, HealthPath: ns.HealthPath,
			TerminationGracePeriodSeconds: ns.TerminationGracePeriodSeconds, RouteTimeoutSeconds: ns.RouteTimeoutSeconds}
	case v1alpha1.WorkloadManifests, v1alpha1.WorkloadHelm:
		b := bundleSpec(rel)
		if spec.Workload.Type == v1alpha1.WorkloadHelm {
			spec.Workload.Helm = b
		} else {
			spec.Workload.Manifests = b
		}
	case v1alpha1.WorkloadStateful:
		ns := nodeServerSpec(prj, rel)
		size, _ := str(rel.ResolvedConfig, "stateful", "size")
		mount, _ := str(rel.ResolvedConfig, "stateful", "mountPath")
		st := &v1alpha1.StatefulWorkload{Image: ns.Image, Command: ns.Command, Port: ns.Port, HealthPath: ns.HealthPath,
			TerminationGracePeriodSeconds: ns.TerminationGracePeriodSeconds, RouteTimeoutSeconds: ns.RouteTimeoutSeconds,
			Size: size, MountPath: mount}
		if n, ok := number(rel.ResolvedConfig, "stateful", "replicas"); ok && n > 0 && n <= 100 {
			st.Replicas = int32(n)
		}
		spec.Workload.Stateful = st
	}
	spec.Workload.Sidecars = sidecarSpecs(rel.ResolvedConfig)
	if len(rel.ResolvedConfig) > 0 {
		b, err := json.Marshal(rel.ResolvedConfig)
		if err != nil {
			return nil, err
		}
		spec.ResolvedConfig = &runtime.RawExtension{Raw: b}
	}
	l := labels(prj.TeamID, prj.ID, env.ID, rel.ID)
	if rel.Pinned {
		l[v1alpha1.LabelPinned] = "true"
	}
	return &v1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: prj.Namespace, Name: CRName(rel.ID), Labels: l},
		Spec:       spec,
	}, nil
}

// bundleSpec is a manifests or helm release's bundle, from the resolved
// config the build wrote (bundleKey, bundleDigest and the plan's expose).
func bundleSpec(rel ReleaseRow) *v1alpha1.BundleWorkload {
	cfg := rel.ResolvedConfig
	b := &v1alpha1.BundleWorkload{}
	b.BundleKey, _ = str(cfg, "bundleKey")
	b.Digest, _ = str(cfg, "bundleDigest")
	svc, _ := str(cfg, rel.Workload, "expose", "service")
	if port, ok := number(cfg, rel.Workload, "expose", "port"); ok && svc != "" && port > 0 && port < 65536 {
		b.Expose = &v1alpha1.BundleExpose{Service: svc, Port: int32(port)}
	}
	return b
}

// Grace periods (terminationGracePeriodSeconds) when ployd.toml sets no
// server.shutdown_grace: Next.js apps drain waitUntil work (main.md,
// "@vercel/functions replacement"), so they get 90 s.
const (
	GraceNextJS  int64 = 90
	GraceDefault int64 = 30
)

// nodeServerSpec resolves a node-server release: the image, port and
// health path ployd-build recorded (else ployd.toml [server], else the
// defaults), the grace period and the route timeout from ployd.toml.
func nodeServerSpec(prj ProjectRow, rel ReleaseRow) *v1alpha1.NodeServerWorkload {
	cfg := rel.ResolvedConfig
	ns := &v1alpha1.NodeServerWorkload{Image: deref(rel.ImageRef), Port: 3000}
	if p := deref(rel.Port); p > 0 {
		ns.Port = p
	} else if p, ok := number(cfg, "server", "port"); ok && p > 0 && p < 65536 {
		ns.Port = int32(p)
	}
	if h := deref(rel.HealthPath); h != "" {
		ns.HealthPath = h
	} else if h, ok := str(cfg, "server", "health_path"); ok {
		ns.HealthPath = h
	}
	if s, ok := str(cfg, "server", "start"); ok && s != "" {
		ns.Command = []string{"/bin/sh", "-c", s}
	}
	grace := GraceDefault
	fw, _ := str(cfg, "build", "framework")
	if fw == "" {
		// resolved_config is ployd-build's plan, whose framework is at the
		// top (WP-15).
		fw, _ = str(cfg, "framework")
	}
	if fw == "" {
		fw = deref(prj.Framework)
	}
	if fw == "nextjs" {
		grace = GraceNextJS
	}
	if s, ok := str(cfg, "server", "shutdown_grace"); ok {
		if d, err := time.ParseDuration(s); err == nil && d >= 0 {
			grace = int64(d / time.Second)
		}
	}
	if g, ok := number(cfg, "server", "shutdownGraceSeconds"); ok && g > 0 {
		grace = g // the plan's resolved [server] shutdown_grace
	}
	ns.TerminationGracePeriodSeconds = &grace
	if s, ok := str(cfg, "server", "route_timeout"); ok {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			ns.RouteTimeoutSeconds = int32(min(d/time.Second, 1<<30))
		}
	}
	// WP-15: the route timeout ployd-build resolved (ployd.toml, else the
	// largest maxDuration) and the static assets ployd-edge serves.
	if t := deref(rel.RouteTimeoutSeconds); t > 0 {
		ns.RouteTimeoutSeconds = t
	}
	ns.StaticMounts = staticMounts(rel)
	return ns
}

// sidecarSpecs are the plan's [[sidecars]] (resolved_config "sidecars"),
// pinned by the scheduler (the CRD refuses one without a digest).
func sidecarSpecs(cfg map[string]any) []v1alpha1.Sidecar {
	list, _ := cfg["sidecars"].([]any)
	var out []v1alpha1.Sidecar
	for _, v := range list {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		sc := v1alpha1.Sidecar{}
		sc.Name, _ = str(m, "name")
		sc.Image, _ = str(m, "pinned")
		sc.CPU, _ = str(m, "cpu")
		sc.Memory, _ = str(m, "memory")
		sc.StartBefore, _ = m["startBefore"].(bool)
		for _, c := range anySlice(m["command"]) {
			sc.Command = append(sc.Command, fmt.Sprint(c))
		}
		for _, p := range anySlice(m["ports"]) {
			if f, ok := p.(float64); ok {
				sc.Ports = append(sc.Ports, int32(f)) //nolint:gosec // the plan bounds ports to 1-65535
			}
		}
		if env, ok := m["env"].(map[string]any); ok {
			for _, k := range slices.Sorted(maps.Keys(env)) {
				sc.Env = append(sc.Env, v1alpha1.SidecarEnv{Name: k, Value: fmt.Sprint(env[k])})
			}
		}
		out = append(out, sc)
	}
	return out
}

func anySlice(v any) []any {
	l, _ := v.([]any)
	return l
}

// StaticPrefix is the path prefix of Next.js's build assets.
const StaticPrefix = "/_next/static/"

// staticMounts are the paths ployd-edge serves for a node-server release
// from its static manifest: /_next/static/ and each public/ file the
// build listed (resolved_config "staticPaths"), all from one manifest.
func staticMounts(rel ReleaseRow) []v1alpha1.StaticMount {
	key := deref(rel.StaticManifestKey)
	if key == "" {
		return nil
	}
	out := []v1alpha1.StaticMount{{PathPrefix: StaticPrefix, ManifestKey: key}}
	if ps, ok := rel.ResolvedConfig["staticPaths"].([]any); ok {
		for _, v := range ps {
			if p, ok := v.(string); ok && strings.HasPrefix(p, "/") && !strings.HasPrefix(p, StaticPrefix) &&
				!strings.HasSuffix(p, "/") && len(out) < 64 {
				out = append(out, v1alpha1.StaticMount{PathPrefix: p, ManifestKey: key})
			}
		}
	}
	return out
}

func lookup(m map[string]any, path ...string) (any, bool) {
	var cur any = m
	for _, k := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = mm[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func str(m map[string]any, path ...string) (string, bool) {
	v, ok := lookup(m, path...)
	s, isStr := v.(string)
	return s, ok && isStr
}

func number(m map[string]any, path ...string) (int64, bool) {
	v, ok := lookup(m, path...)
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

// apply server-side applies obj (spec, labels and an owner reference to
// owner, which controls it) unless the live object is paused.
func (p *Projector) apply(ctx context.Context, obj client.Object, owner client.Object) error {
	gvk, err := apiutil.GVKForObject(obj, p.Client.Scheme())
	if err != nil {
		return err
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvk)
	switch err := p.Client.Get(ctx, client.ObjectKeyFromObject(obj), live); {
	case err == nil:
		if paused(live.GetAnnotations()) {
			obj.SetUID(live.GetUID())
			return nil
		}
	case !apierrors.IsNotFound(err):
		return err
	}
	if owner != nil {
		ogvk, err := apiutil.GVKForObject(owner, p.Client.Scheme())
		if err != nil {
			return err
		}
		if owner.GetUID() == "" {
			return fmt.Errorf("owner %s/%s has no UID", owner.GetNamespace(), owner.GetName())
		}
		t := true
		obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: ogvk.GroupVersion().String(), Kind: ogvk.Kind,
			Name: owner.GetName(), UID: owner.GetUID(), Controller: &t, BlockOwnerDeletion: &t}})
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return err
	}
	delete(m, "status")
	if md, ok := m["metadata"].(map[string]any); ok {
		delete(md, "creationTimestamp")
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetGroupVersionKind(gvk)
	if err := applyUnstructured(ctx, p.Client, u); err != nil {
		return err
	}
	obj.SetUID(u.GetUID())
	return nil
}

func applyUnstructured(ctx context.Context, c client.Client, u *unstructured.Unstructured) error {
	return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(FieldOwner), client.ForceOwnership)
}

// deleteAll deletes every object of list's kind labelled key=id (in any
// namespace), unless paused.
func (p *Projector) deleteAll(ctx context.Context, list client.ObjectList, key, id string) error {
	if err := p.Client.List(ctx, list, client.MatchingLabels{key: id, v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}); err != nil {
		return err
	}
	objs, err := metaItems(list)
	if err != nil {
		return err
	}
	for _, o := range objs {
		if paused(o.GetAnnotations()) {
			continue
		}
		if err := p.Client.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func metaItems(list client.ObjectList) ([]client.Object, error) {
	var out []client.Object
	switch l := list.(type) {
	case *v1alpha1.ProjectList:
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	case *v1alpha1.EnvironmentList:
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	case *v1alpha1.ReleaseList:
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	case *v1alpha1.JobList:
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	case *v1alpha1.DomainList:
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	default:
		return nil, fmt.Errorf("unsupported list %T", list)
	}
	return out, nil
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
