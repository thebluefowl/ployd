// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/bundle"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/teamquota"
)

// WorkloadConfig configures how environments run their releases (WP-13).
type WorkloadConfig struct {
	// MinReplicas of a production server app (chart workloads.minReplicas:
	// 2 in the standard profile, 1 in small). Default 1.
	MinReplicas int32
	// MaxReplicas is the ceiling when the team's settings name none
	// (teams.quota.maxReplicas). Default 4.
	MaxReplicas int32
	// RolloutTimeout is how long new pods may take to become ready before
	// the deploy fails (Deployment progress deadline). Default 5 min.
	RolloutTimeout time.Duration
	// NodeServer configures the node-server driver.
	NodeServer workload.NodeServer
	// Hooks are deploy-time extension points (pre-deploy, WP-30).
	Hooks workload.Hooks
	// FeaturesOf turns on per-release features (SQLite, WP-21); nil: none.
	FeaturesOf func(*v1alpha1.Release) workload.Features
	// Bundles reads the manifest bundles of manifests and helm releases
	// (WP-29) from object storage; nil refuses those releases.
	Bundles BundleReader
	// Network, when set, is the NetworkPolicy of every team namespace.
	Network *workload.NetworkRules
	// Inflight, when set, holds a preview's sleep until its pods report no
	// pending waitUntil work or requests (WP-16, workload.InflightProbe).
	Inflight PendingProbe
}

// BundleReader reads an object by key (internal/build/objstore.Store's Get).
type BundleReader interface {
	Get(ctx context.Context, key string) ([]byte, error)
}

// PendingProbe reads the pending work of an environment's pods.
type PendingProbe interface {
	Pending(ctx context.Context, pods []client.Object) (int, error)
}

// requeueSleepWait is how often a preview waiting to sleep is polled.
const requeueSleepWait = 10 * time.Second

// EnvSecretSuffix names the per-Environment Secret: <environment CR>-env.
const EnvSecretSuffix = "-env"

// EnvironmentReconciler keeps each Environment CR equal to its Postgres
// row and makes it serve its Release through the release's workload driver
// (spa: an HTTPRoute to ployd-edge; node-server: Deployment, Service,
// HTTPRoute, HPA): status (current release, phase, Ready), the state
// mirrored to Postgres and, once per pointer swap, deploy.succeeded (or,
// once per release, deploy.failed). It also garbage-collects the
// environment's old releases.
type EnvironmentReconciler struct {
	Client client.Client
	// Reader reads pods and Secrets straight from the API server (they are
	// not cached cluster-wide).
	Reader    client.Reader
	Store     *Store
	Projector *Projector
	Gateway   GatewayConfig
	Drivers   workload.Registry
	Workloads WorkloadConfig
	// Keep is how many releases GC keeps (default KeepReleases).
	Keep int

	// bundles caches bundles by digest (content-addressed, so never stale).
	bundleMu sync.Mutex
	bundles  map[string][]byte
}

// phaseOf maps a Postgres environment state to the CR phase.
var phaseOf = map[string]v1alpha1.EnvironmentPhase{
	"building": v1alpha1.PhaseBuilding, "running": v1alpha1.PhaseRunning, "sleeping": v1alpha1.PhaseSleeping,
	"waking": v1alpha1.PhaseWaking, "queued": v1alpha1.PhaseQueued, "failed": v1alpha1.PhaseFailed,
}

// requeueRolling is how often a rollout in progress is looked at again
// (pods are not watched).
const requeueRolling = 3 * time.Second

// Reconcile implements reconcile.Reconciler.
func (r *EnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var env v1alpha1.Environment
	err := r.Client.Get(ctx, req.NamespacedName, &env)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if err == nil && paused(env.Annotations) {
		return ctrl.Result{}, nil
	}
	id := IDFromCRName(req.Name)
	if err := r.Projector.ApplyEnvironment(ctx, id); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.gc(ctx, id, req.Namespace); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Client.Get(ctx, req.NamespacedName, &env); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	row, err := r.Store.Environment(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	// The cache can lag the apply above: never render a release the row no
	// longer points at (it would put the previous release's Deployment back).
	want := ""
	if row.CurrentReleaseID != nil {
		want = CRName(*row.CurrentReleaseID)
	}
	if releaseRefName(&env) != want {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	before := env.Status.DeepCopy()
	var rel *v1alpha1.Release
	if env.Spec.ReleaseRef != nil {
		rel = &v1alpha1.Release{}
		err := r.Client.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: env.Spec.ReleaseRef.Name}, rel)
		if apierrors.IsNotFound(err) {
			rel = nil // the Release watch brings us back when it appears
		} else if err != nil {
			return ctrl.Result{}, err
		}
	}
	ready := rel != nil && meta.IsStatusConditionTrue(rel.Status.Conditions, v1alpha1.ConditionReady)
	var drv workload.Driver
	if ready {
		drv, _ = r.Drivers.For(rel.Spec.Workload.Type)
	}

	var res ctrl.Result
	switch {
	case env.Spec.ReleaseRef == nil:
		env.Status.Phase = phaseOr(row.State, v1alpha1.PhaseBuilding)
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "NoRelease", "no release yet", env.Generation))
		if err := r.prune(ctx, &env, nil); err != nil {
			return ctrl.Result{}, err
		}
	case !ready:
		// Leave what runs alone until the release is recorded.
		if env.Status.Phase == "" {
			env.Status.Phase = v1alpha1.PhaseBuilding
		}
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "ReleasePending",
			"waiting for release "+env.Spec.ReleaseRef.Name, env.Generation))
	case drv == nil:
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "WorkloadNotSupported",
			"workload "+string(rel.Spec.Workload.Type)+" is not served yet", env.Generation))
		if err := r.prune(ctx, &env, nil); err != nil {
			return ctrl.Result{}, err
		}
	default:
		if res, err = r.serve(ctx, &env, rel, drv, row); err != nil {
			return ctrl.Result{}, err
		}
	}
	env.Status.ObservedGeneration = env.Generation
	if !equality.Semantic.DeepEqual(before, &env.Status) {
		if err := r.Client.Status().Update(ctx, &env); err != nil {
			return ctrl.Result{}, err
		}
	}
	return res, nil
}

func releaseRefName(env *v1alpha1.Environment) string {
	if env.Spec.ReleaseRef == nil {
		return ""
	}
	return env.Spec.ReleaseRef.Name
}

func phaseOr(state string, def v1alpha1.EnvironmentPhase) v1alpha1.EnvironmentPhase {
	if p, ok := phaseOf[state]; ok {
		return p
	}
	return def
}

// serve renders the release with its driver, applies the objects, judges
// the rollout and records the outcome (status, Postgres, events).
func (r *EnvironmentReconciler) serve(ctx context.Context, env *v1alpha1.Environment, rel *v1alpha1.Release,
	drv workload.Driver, row EnvironmentRow) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	in, err := r.input(ctx, env, rel, drv, row)
	var ext *externalPending
	if errors.As(err, &ext) {
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, ext.Reason, ext.Message, env.Generation))
		return ctrl.Result{RequeueAfter: externalWait}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if env.Status.CurrentRelease != rel.Name {
		done, err := r.Workloads.Hooks.RunPreDeploy(ctx, in)
		var pre *workload.PreDeployError
		if errors.As(err, &pre) {
			return r.preDeployFailed(ctx, env, rel, row, pre)
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "PreDeploy",
				"running the pre-deploy command of "+rel.Name, env.Generation))
			return ctrl.Result{RequeueAfter: requeueRolling}, nil
		}
	}
	objs, err := drv.Render(in)
	if err != nil {
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "RenderFailed", err.Error(), env.Generation))
		return ctrl.Result{}, nil
	}
	asleep := false
	if s, ok := drv.(workload.Sleeper); ok {
		if env.Spec.Asleep {
			if wait, err := r.pendingBeforeSleep(ctx, env); err != nil || wait != "" {
				if err != nil {
					logger.Info("not sleeping yet: pending work unknown", "environment", row.ID, "error", err.Error())
					wait = "pending work could not be read: " + err.Error()
				}
				meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionTrue, "WaitingToSleep", wait, env.Generation))
				return ctrl.Result{RequeueAfter: requeueSleepWait}, nil
			}
			objs, asleep = s.Sleep(objs), true
		} else {
			objs = s.Wake(objs)
		}
	}
	for _, o := range objs {
		if err := r.applyOwned(ctx, env, o); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.prune(ctx, env, objs); err != nil {
		return ctrl.Result{}, err
	}
	live, err := r.live(ctx, env, objs)
	if err != nil {
		return ctrl.Result{}, err
	}
	rd := drv.Ready(in, live)
	env.Status.ReadyReplicas = rd.ReadyReplicas
	var requeue time.Duration
	if in.ExternalSecret != "" {
		requeue = externalRecheck // a rotated value rolls the pods
	}
	if in.Features.SQLite && rd.Ready && !asleep {
		after, err := r.sqliteServing(ctx, env, row)
		if err != nil {
			return ctrl.Result{}, err
		}
		if requeue == 0 || after < requeue {
			requeue = after
		}
	}

	relRow, err := r.Store.Release(ctx, IDFromCRName(rel.Name))
	if err != nil {
		return ctrl.Result{}, err
	}
	team, project := env.Labels[v1alpha1.LabelTeam], env.Labels[v1alpha1.LabelProject]
	switch {
	case rd.Ready && asleep && env.Status.CurrentRelease != rel.Name:
		// Zero pods are "ready", but this release never ran: record no
		// success (deploy.succeeded comes when the preview wakes and serves).
		env.Status.Phase = v1alpha1.PhaseSleeping
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionTrue, "Asleep",
			"asleep; "+rel.Name+" has not started yet", env.Generation))
		return ctrl.Result{}, r.Store.SetState(ctx, row.ID, "sleeping")
	case rd.Ready:
		env.Status.CurrentRelease = rel.Name
		env.Status.ManifestKey = ""
		if rel.Spec.Workload.SPA != nil {
			env.Status.ManifestKey = rel.Spec.Workload.SPA.ManifestKey
		}
		env.Status.Phase = v1alpha1.PhaseRunning
		reason := "Serving"
		if asleep {
			env.Status.Phase, reason = v1alpha1.PhaseSleeping, "Asleep"
		}
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionTrue, reason, rd.Message, env.Generation))
		wrote, err := r.Store.MarkDeployed(ctx, Deploy{TeamID: team, ProjectID: project, EnvironmentID: row.ID,
			Release: relRow, URL: "https://" + env.Spec.Hostnames[0] + "/"})
		if err != nil {
			return ctrl.Result{}, err
		}
		if wrote {
			deploysTotal.Inc()
			logger.Info("deploy succeeded", "environment", row.ID, "release", relRow.ID)
		}
		if asleep {
			return ctrl.Result{}, r.Store.SetState(ctx, row.ID, "sleeping")
		}
		if _, err := r.Store.MarkWoken(ctx, team, project, row.ID); err != nil {
			return ctrl.Result{}, err
		}
		if row.State == "sleeping" {
			return ctrl.Result{RequeueAfter: requeue}, r.Store.SetState(ctx, row.ID, "running")
		}
		return ctrl.Result{RequeueAfter: requeue}, nil
	case rd.Failed:
		env.Status.Phase = v1alpha1.PhaseFailed
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "RolloutFailed",
			rd.Reason+": "+rd.Message, env.Generation))
		wrote, err := r.Store.MarkFailed(ctx, Failure{TeamID: team, ProjectID: project, EnvironmentID: row.ID,
			Release: relRow, Reason: rd.Reason, Message: rd.Message})
		if err != nil {
			return ctrl.Result{}, err
		}
		if wrote {
			deployFailuresTotal.Inc()
			logger.Info("deploy failed; the previous release keeps serving", "environment", row.ID,
				"release", relRow.ID, "reason", rd.Reason, "message", rd.Message)
		}
		// Watch for a late recovery (a flaky first start).
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	default:
		switch {
		case row.State == "waking":
			env.Status.Phase = v1alpha1.PhaseWaking
		case env.Status.Phase == "" || env.Status.Phase == v1alpha1.PhaseSleeping && !asleep:
			env.Status.Phase = phaseOr(row.State, v1alpha1.PhaseBuilding)
		}
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "RollingOut", rd.Message, env.Generation))
		return ctrl.Result{RequeueAfter: requeueRolling}, nil
	}
}

// sqliteRecheck is how often a running SQLite app's database size is read.
const sqliteRecheck = 5 * time.Minute

// sqliteServing runs while a SQLite app serves: it records that a requested
// restore was applied (the next render drops the request and the pod
// restarts once more, to the latest state) and the file's size, which the
// guard keeps in its Lease.
func (r *EnvironmentReconciler) sqliteServing(ctx context.Context, env *v1alpha1.Environment, row EnvironmentRow) (time.Duration, error) {
	if env.Spec.DatabaseRestoreTo != nil {
		if err := r.Store.DBRestoreApplied(ctx, row.ID); err != nil {
			return 0, err
		}
		if err := r.Projector.ApplyEnvironment(ctx, row.ID); err != nil {
			return 0, err
		}
	}
	var l coordinationv1.Lease
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: env.Name + workload.SQLiteSuffix}, &l)
	if err != nil {
		return sqliteRecheck, client.IgnoreNotFound(err)
	}
	if n, err := strconv.ParseInt(l.Annotations[workload.AnnotationDBSize], 10, 64); err == nil {
		return sqliteRecheck, r.Store.SetDBSize(ctx, row.ID, n)
	}
	return sqliteRecheck, nil
}

// pendingBeforeSleep says why a preview may not sleep yet: its pods still
// have waitUntil work or requests in progress ("" when it may).
func (r *EnvironmentReconciler) pendingBeforeSleep(ctx context.Context, env *v1alpha1.Environment) (string, error) {
	if r.Workloads.Inflight == nil {
		return "", nil
	}
	var pods corev1.PodList
	if err := r.Reader.List(ctx, &pods, client.InNamespace(env.Namespace),
		client.MatchingLabels{v1alpha1.LabelEnvironment: env.Spec.ID}); err != nil {
		return "", err
	}
	objs := make([]client.Object, 0, len(pods.Items))
	for i := range pods.Items {
		objs = append(objs, &pods.Items[i])
	}
	n, err := r.Workloads.Inflight.Pending(ctx, objs)
	if err != nil || n == 0 {
		return "", err
	}
	return fmt.Sprintf("waiting for %d pending task(s) to finish before sleeping", n), nil
}

// preDeployFailed records a release whose pre-deploy command failed: the
// environment is Failed and deploy.failed (pre_deploy_failed) is written
// once. Nothing of the release was rendered, so the previous release keeps
// serving untouched.
func (r *EnvironmentReconciler) preDeployFailed(ctx context.Context, env *v1alpha1.Environment, rel *v1alpha1.Release,
	row EnvironmentRow, pre *workload.PreDeployError) (ctrl.Result, error) {
	relRow, err := r.Store.Release(ctx, IDFromCRName(rel.Name))
	if err != nil {
		return ctrl.Result{}, err
	}
	env.Status.Phase = v1alpha1.PhaseFailed
	meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "PreDeployFailed",
		pre.Message, env.Generation))
	wrote, err := r.Store.MarkFailed(ctx, Failure{TeamID: env.Labels[v1alpha1.LabelTeam],
		ProjectID: env.Labels[v1alpha1.LabelProject], EnvironmentID: row.ID, Release: relRow,
		Reason: ReasonPreDeployFailed, Message: pre.Message})
	if err != nil {
		return ctrl.Result{}, err
	}
	if wrote {
		deployFailuresTotal.Inc()
		log.FromContext(ctx).Info("pre-deploy command failed; the previous release keeps serving",
			"environment", row.ID, "release", relRow.ID, "message", pre.Message)
	}
	return ctrl.Result{}, nil
}

// input gathers what the driver renders from.
func (r *EnvironmentReconciler) input(ctx context.Context, env *v1alpha1.Environment, rel *v1alpha1.Release,
	drv workload.Driver, row EnvironmentRow) (workload.Input, error) {
	prj, err := r.Store.Project(ctx, row.ProjectID)
	if err != nil {
		return workload.Input{}, err
	}
	var cfg v1alpha1.PloydConfig
	if r.Gateway.Enabled {
		if err := r.Client.Get(ctx, types.NamespacedName{Name: PloydConfigName}, &cfg); client.IgnoreNotFound(err) != nil {
			return workload.Input{}, err
		}
	}
	wc := r.Workloads
	in := workload.Input{
		Environment: env, Release: rel, TeamID: prj.TeamID, ProjectID: prj.ID, MemoryMiB: prj.RuntimeMemoryMiB,
		Route:                 routeFor(r.Gateway, env.Spec.Hostnames, domains(&cfg)),
		Scaling:               workload.Scaling{Min: 1, Max: 1},
		RolloutTimeoutSeconds: int32(min(wc.RolloutTimeout/time.Second, 1<<30)), //nolint:gosec // bounded above
	}
	if env.Spec.Kind == v1alpha1.EnvironmentProduction {
		lo := max(wc.MinReplicas, 1)
		hi := wc.MaxReplicas
		if hi <= 0 {
			hi = 4
		}
		// The install's default team quota (PloydConfig spec.teamQuota,
		// WP-18), then the team's own.
		if q, err := r.installTeamQuota(ctx, &cfg); err != nil {
			return workload.Input{}, err
		} else if q != nil && q.MaxReplicas > 0 {
			hi = q.MaxReplicas
		}
		if prj.MaxReplicas != nil && *prj.MaxReplicas > 0 {
			hi = *prj.MaxReplicas
		}
		in.Scaling = workload.Scaling{Min: lo, Max: max(hi, lo), HPA: true}
	}
	if wc.FeaturesOf != nil {
		in.Features = wc.FeaturesOf(rel)
	}
	if env.Spec.Database == "sqlite" {
		in.Features.SQLite = true
		// The pre-deploy command runs in the new pod, on the restored file
		// (a rollback skips it, as for every app).
		if rel.Spec.Source != v1alpha1.SourceRollback {
			in.Features.PreDeploy, _ = PreDeployOf(rel, 0)
		}
	}
	if b := bundleOf(rel); b != nil {
		if in.Bundle, err = r.bundle(ctx, b); err != nil {
			return workload.Input{}, err
		}
	}
	if drv.Type() == v1alpha1.WorkloadStateful {
		if in.Storage, err = r.storage(ctx, &cfg, prj.TeamID); err != nil {
			return workload.Input{}, err
		}
	}
	if drv.Type() != v1alpha1.WorkloadSPA {
		if in.EnvSecret, in.EnvHash, err = r.envSecret(ctx, env, rel, prj, row); err != nil {
			return workload.Input{}, err
		}
		if in.ExternalSecret, in.ExternalHash, err = r.externalEnv(ctx, env, prj, row); err != nil {
			return workload.Input{}, err
		}
	}
	return in, nil
}

func bundleOf(rel *v1alpha1.Release) *v1alpha1.BundleWorkload {
	if w := rel.Spec.Workload; w.Manifests != nil {
		return w.Manifests
	} else if w.Helm != nil {
		return w.Helm
	}
	return nil
}

// bundle reads a release's manifest bundle, checked against its digest.
func (r *EnvironmentReconciler) bundle(ctx context.Context, w *v1alpha1.BundleWorkload) ([]byte, error) {
	r.bundleMu.Lock()
	b, ok := r.bundles[w.Digest]
	r.bundleMu.Unlock()
	if ok {
		return b, nil
	}
	if r.Workloads.Bundles == nil {
		return nil, errors.New("manifests and helm releases need object storage (PLOYD_S3_ENDPOINT)")
	}
	b, err := r.Workloads.Bundles.Get(ctx, w.BundleKey)
	if err != nil {
		return nil, fmt.Errorf("reading bundle %s: %w", w.BundleKey, err)
	}
	if got := bundle.Digest(b); got != w.Digest {
		return nil, fmt.Errorf("bundle %s has digest %s, not %s", w.BundleKey, got, w.Digest)
	}
	r.bundleMu.Lock()
	if len(r.bundles) >= 32 {
		clear(r.bundles)
	}
	if r.bundles == nil {
		r.bundles = map[string][]byte{}
	}
	r.bundles[w.Digest] = b
	r.bundleMu.Unlock()
	return b, nil
}

// envSecret materialises the environment's runtime env (decrypted from
// Postgres) into its Secret and returns the Secret's name and content hash.
// The pods' values change only with a deploy: while the Deployment already
// runs this release with an env hash whose Secret is intact, that Secret is
// left as it is, so saving a variable takes effect on the next deploy (or
// rollback, which keeps today's values: UC1). Adding or removing a variable
// is the exception (a generated CRON_SECRET must reach running pods): the
// Secret is rewritten and the pods roll.
func (r *EnvironmentReconciler) envSecret(ctx context.Context, env *v1alpha1.Environment, rel *v1alpha1.Release,
	prj ProjectRow, row EnvironmentRow) (string, string, error) {
	name := env.Name + EnvSecretSuffix
	values, err := r.Store.RuntimeEnv(ctx, prj, row)
	if err != nil {
		return "", "", err
	}
	tpl, err := r.podTemplate(ctx, env)
	if err != nil {
		return "", "", err
	}
	if tpl != nil && tpl.Labels[v1alpha1.LabelRelease] == rel.Spec.ID {
		if h := tpl.Annotations[workload.AnnotationEnvHash]; h != "" {
			var sec corev1.Secret
			err := r.Reader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &sec)
			if err == nil && sec.Annotations[workload.AnnotationEnvHash] == h && sameKeys(sec.Data, values) {
				return name, h, nil
			}
			if err != nil && !apierrors.IsNotFound(err) {
				return "", "", err
			}
		}
	}
	h := envHash(values)
	data := make(map[string][]byte, len(values))
	for k, v := range values {
		data[k] = []byte(v)
	}
	sec := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: name,
			Labels:      labels(prj.TeamID, prj.ID, row.ID, ""),
			Annotations: map[string]string{workload.AnnotationEnvHash: h}},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if err := r.applyOwned(ctx, env, sec); err != nil {
		return "", "", err
	}
	return name, h, nil
}

// podTemplate is the pod template of the environment's live Deployment (or
// StatefulSet, for a SQLite app); nil when it has neither.
func (r *EnvironmentReconciler) podTemplate(ctx context.Context, env *v1alpha1.Environment) (*corev1.PodTemplateSpec, error) {
	key := types.NamespacedName{Namespace: env.Namespace, Name: env.Name}
	var dep appsv1.Deployment
	err := r.Client.Get(ctx, key, &dep)
	if err == nil {
		return &dep.Spec.Template, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	var sts appsv1.StatefulSet
	if err = r.Client.Get(ctx, key, &sts); err == nil {
		return &sts.Spec.Template, nil
	}
	return nil, client.IgnoreNotFound(err)
}

// sameKeys reports whether the Secret holds exactly the variables in values.
func sameKeys(data map[string][]byte, values map[string]string) bool {
	if len(data) != len(values) {
		return false
	}
	for k := range values {
		if _, ok := data[k]; !ok {
			return false
		}
	}
	return true
}

// envHash is a stable hash of env values.
func envHash(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(values[k]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// applyOwned server-side applies o; an object in the environment's
// namespace is owned (controlled) by the Environment.
func (r *EnvironmentReconciler) applyOwned(ctx context.Context, env *v1alpha1.Environment, o client.Object) error {
	if o.GetNamespace() == env.Namespace {
		t := true
		o.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Environment",
			Name: env.Name, UID: env.UID, Controller: &t, BlockOwnerDeletion: &t}})
	}
	u, err := toUnstructured(r.Client.Scheme(), o)
	if err != nil {
		return err
	}
	return applyUnstructured(ctx, r.Client, u)
}

func toUnstructured(s *runtime.Scheme, o client.Object) (*unstructured.Unstructured, error) {
	if u, ok := o.(*unstructured.Unstructured); ok {
		return u, nil
	}
	gvk, err := apiutil.GVKForObject(o, s)
	if err != nil {
		return nil, err
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		return nil, err
	}
	delete(m, "status")
	if md, ok := m["metadata"].(map[string]any); ok {
		delete(md, "creationTimestamp")
	}
	if spec, ok := m["spec"].(map[string]any); ok {
		if tpl, ok := spec["template"].(map[string]any); ok {
			if md, ok := tpl["metadata"].(map[string]any); ok {
				delete(md, "creationTimestamp")
			}
		}
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetGroupVersionKind(gvk)
	return u, nil
}

// prune deletes, in the environment's namespace, every object a driver may
// render (named after the Environment) that is not in keep: an HPA once a
// preview sleeps, a route with no hostname, a previous workload type's
// Deployment.
func (r *EnvironmentReconciler) prune(ctx context.Context, env *v1alpha1.Environment, keep []client.Object) error {
	kept := map[string]bool{}
	for _, o := range keep {
		if o.GetNamespace() == env.Namespace {
			kept[kindName(r.Client.Scheme(), o)] = true
		}
	}
	done := map[string]bool{}
	for _, t := range r.Drivers.Types() {
		d, _ := r.Drivers.For(t)
		for _, k := range d.Kinds() {
			u, ok := k.(*unstructured.Unstructured)
			if ok && !r.Gateway.Enabled {
				continue // Gateway API kinds exist only when the operator manages the Gateway
			}
			kind := kindName(r.Client.Scheme(), k)
			if kept[kind] || done[kind] {
				continue
			}
			done[kind] = true
			var o client.Object
			if ok {
				o = workload.Unstructured(u.GroupVersionKind(), env.Namespace, env.Name)
			} else {
				o = k.DeepCopyObject().(client.Object)
				o.SetNamespace(env.Namespace)
				o.SetName(env.Name)
			}
			if err := r.Client.Delete(ctx, o); client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
				return err
			}
		}
	}
	return r.pruneBundle(ctx, env, keep)
}

// pruneBundle deletes the objects of a manifests or helm release a newer
// release no longer has: those of the Pruner drivers' kinds that carry the
// environment's and the bundle label and are not in keep.
func (r *EnvironmentReconciler) pruneBundle(ctx context.Context, env *v1alpha1.Environment, keep []client.Object) error {
	kept := map[string]bool{}
	for _, o := range keep {
		kept[kindName(r.Client.Scheme(), o)+"/"+o.GetName()] = true
	}
	done := map[string]bool{}
	for _, t := range r.Drivers.Types() {
		d, _ := r.Drivers.For(t)
		p, ok := d.(workload.Pruner)
		if !ok {
			continue
		}
		for _, k := range p.PruneKinds() {
			gvk, err := apiutil.GVKForObject(k, r.Client.Scheme())
			if err != nil {
				return err
			}
			if done[gvk.String()] {
				continue
			}
			done[gvk.String()] = true
			var l unstructured.UnstructuredList
			l.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
			if err := r.Client.List(ctx, &l, client.InNamespace(env.Namespace), client.MatchingLabels{
				v1alpha1.LabelEnvironment: env.Spec.ID, v1alpha1.LabelBundle: "true"}); err != nil {
				return err
			}
			for i := range l.Items {
				o := &l.Items[i]
				if !kept[gvk.GroupKind().String()+"/"+o.GetName()] {
					if err := r.Client.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func kindName(s *runtime.Scheme, o client.Object) string {
	if u, ok := o.(*unstructured.Unstructured); ok {
		return u.GroupVersionKind().GroupKind().String()
	}
	gvk, err := apiutil.GVKForObject(o, s)
	if err != nil {
		return ""
	}
	return gvk.GroupKind().String()
}

// live reads back what was applied, and the environment's pods.
func (r *EnvironmentReconciler) live(ctx context.Context, env *v1alpha1.Environment, objs []client.Object) (workload.Live, error) {
	var l workload.Live
	for _, o := range objs {
		cp := o.DeepCopyObject().(client.Object)
		err := r.Client.Get(ctx, client.ObjectKeyFromObject(o), cp)
		switch {
		case apierrors.IsNotFound(err):
			cp = nil
		case err != nil:
			return l, err
		}
		l.Objects = append(l.Objects, cp)
	}
	var pods corev1.PodList
	if err := r.Reader.List(ctx, &pods, client.InNamespace(env.Namespace),
		client.MatchingLabels{v1alpha1.LabelEnvironment: env.Spec.ID}); err != nil {
		return l, err
	}
	for i := range pods.Items {
		l.Pods = append(l.Pods, &pods.Items[i])
	}
	return l, nil
}

// storage is what a stateful app's volumes are made with: the install's
// StorageClass and the team's storage quota.
func (r *EnvironmentReconciler) storage(ctx context.Context, cfg *v1alpha1.PloydConfig, teamID string) (workload.Storage, error) {
	if cfg.Name == "" {
		if err := r.Client.Get(ctx, types.NamespacedName{Name: PloydConfigName}, cfg); client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
			return workload.Storage{}, err
		}
	}
	team, err := r.Store.Team(ctx, teamID)
	if err != nil {
		return workload.Storage{}, err
	}
	q := teamquota.Effective(cfg.Spec.TeamQuota, teamquota.FromMap(team.Quota))
	return workload.Storage{Class: cfg.Spec.StorageClass, Quota: q.Storage}, nil
}

// installTeamQuota is PloydConfig spec.teamQuota; cfg is the copy input
// already read (only when the Gateway is enabled), else it is read here.
func (r *EnvironmentReconciler) installTeamQuota(ctx context.Context, cfg *v1alpha1.PloydConfig) (*v1alpha1.TeamQuotaSpec, error) {
	if cfg.Name != "" {
		return cfg.Spec.TeamQuota, nil
	}
	var c v1alpha1.PloydConfig
	if err := r.Client.Get(ctx, types.NamespacedName{Name: PloydConfigName}, &c); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	return c.Spec.TeamQuota, nil
}
