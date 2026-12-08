// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// PloydConfigName is the one install-wide PloydConfig.
const PloydConfigName = "ployd"

// ProjectReconciler keeps each Project CR equal to its Postgres row and
// reports it Ready.
type ProjectReconciler struct {
	Client    client.Client
	Store     *Store
	Projector *Projector
}

// Reconcile implements reconcile.Reconciler.
func (r *ProjectReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var prj v1alpha1.Project
	if err := r.Client.Get(ctx, req.NamespacedName, &prj); apierrors.IsNotFound(err) {
		// Deleted by hand? Put it back if Postgres still has it here.
		row, err := r.Store.ProjectBySlug(ctx, req.Name)
		if errors.Is(err, ErrNotFound) || (err == nil && row.Namespace != req.Namespace) {
			return ctrl.Result{}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.Projector.ApplyProject(ctx, row.ID)
	} else if err != nil {
		return ctrl.Result{}, err
	}
	if paused(prj.Annotations) {
		return ctrl.Result{}, nil
	}
	id := prj.Labels[v1alpha1.LabelProject]
	if id == "" {
		id = prj.Spec.ID
	}
	row, err := r.Store.Project(ctx, id)
	if errors.Is(err, ErrNotFound) || (err == nil && (row.Slug != prj.Name || row.Namespace != prj.Namespace)) {
		// Gone from Postgres, or a stray copy under another name.
		return ctrl.Result{}, client.IgnoreNotFound(r.Client.Delete(ctx, &prj))
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Projector.ApplyProject(ctx, id); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Client.Get(ctx, req.NamespacedName, &prj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, setReady(ctx, r.Client, &prj, &prj.Status.Conditions, &prj.Status.ObservedGeneration,
		metav1.ConditionTrue, "Projected", "matches Postgres")
}

// ReleaseReconciler keeps each Release CR equal to its Postgres row (a
// pruned or deleted release loses its CR) and marks it Ready: a Release is
// a pointer record, ready once its artifact is recorded.
type ReleaseReconciler struct {
	Client    client.Client
	Projector *Projector
}

// Reconcile implements reconcile.Reconciler.
func (r *ReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var rel v1alpha1.Release
	err := r.Client.Get(ctx, req.NamespacedName, &rel)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if err == nil && paused(rel.Annotations) {
		return ctrl.Result{}, nil
	}
	if err := r.Projector.ApplyRelease(ctx, IDFromCRName(req.Name)); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Client.Get(ctx, req.NamespacedName, &rel); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	status, reason, msg := metav1.ConditionFalse, "NoArtifact", "the release records no artifact"
	switch w := rel.Spec.Workload; {
	case w.SPA != nil && w.SPA.ManifestKey != "":
		status, reason, msg = metav1.ConditionTrue, "ManifestRecorded", w.SPA.ManifestKey
	case w.NodeServer != nil && w.NodeServer.Image != "":
		status, reason, msg = metav1.ConditionTrue, "ImageRecorded", w.NodeServer.Image
	}
	return ctrl.Result{}, setReady(ctx, r.Client, &rel, &rel.Status.Conditions, nil, status, reason, msg)
}

// EnvironmentReconciler keeps each Environment CR equal to its Postgres
// row and, for SPAs, makes it serve its Release: status (current release,
// manifest key, Ready), the HTTPRoute to ployd-edge, the deploy.succeeded
// event and the state mirrored to Postgres. It also garbage-collects the
// environment's old releases.
type EnvironmentReconciler struct {
	Client    client.Client
	Store     *Store
	Projector *Projector
	Gateway   GatewayConfig
	// Keep is how many releases GC keeps (default KeepReleases).
	Keep int
}

// phaseOf maps a Postgres environment state to the CR phase.
var phaseOf = map[string]v1alpha1.EnvironmentPhase{
	"building": v1alpha1.PhaseBuilding, "running": v1alpha1.PhaseRunning, "sleeping": v1alpha1.PhaseSleeping,
	"waking": v1alpha1.PhaseWaking, "queued": v1alpha1.PhaseQueued, "failed": v1alpha1.PhaseFailed,
}

// Reconcile implements reconcile.Reconciler.
func (r *EnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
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

	switch {
	case env.Spec.ReleaseRef == nil:
		env.Status.Phase = phaseOr(row.State, v1alpha1.PhaseBuilding)
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "NoRelease", "no release yet", env.Generation))
	case !ready:
		if env.Status.Phase == "" {
			env.Status.Phase = v1alpha1.PhaseBuilding
		}
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "ReleasePending",
			"waiting for release "+env.Spec.ReleaseRef.Name, env.Generation))
	case rel.Spec.Workload.Type != v1alpha1.WorkloadSPA:
		// Server apps (Deployments, Services) are WP-13.
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionFalse, "WorkloadNotSupported",
			"workload "+string(rel.Spec.Workload.Type)+" is not served yet", env.Generation))
	default:
		env.Status.Phase = v1alpha1.PhaseRunning
		env.Status.CurrentRelease = rel.Name
		env.Status.ManifestKey = rel.Spec.Workload.SPA.ManifestKey
		meta.SetStatusCondition(&env.Status.Conditions, cond(metav1.ConditionTrue, "Serving",
			"serving "+rel.Spec.Workload.SPA.ManifestKey, env.Generation))
	}
	env.Status.ObservedGeneration = env.Generation

	serving := ready && rel.Spec.Workload.Type == v1alpha1.WorkloadSPA
	if err := r.route(ctx, &env, serving); err != nil {
		return ctrl.Result{}, err
	}
	if !equality.Semantic.DeepEqual(before, &env.Status) {
		if err := r.Client.Status().Update(ctx, &env); err != nil {
			return ctrl.Result{}, err
		}
	}
	if serving {
		relRow, err := r.Store.Release(ctx, IDFromCRName(rel.Name))
		if err != nil {
			return ctrl.Result{}, err
		}
		wrote, err := r.Store.MarkDeployed(ctx, Deploy{
			TeamID: env.Labels[v1alpha1.LabelTeam], ProjectID: env.Labels[v1alpha1.LabelProject],
			EnvironmentID: id, Release: relRow, URL: "https://" + env.Spec.Hostnames[0] + "/",
		})
		if err != nil {
			return ctrl.Result{}, err
		}
		if wrote {
			deploysTotal.Inc()
			logger.Info("deploy succeeded", "environment", id, "release", relRow.ID)
		}
	}
	return ctrl.Result{}, nil
}

func phaseOr(state string, def v1alpha1.EnvironmentPhase) v1alpha1.EnvironmentPhase {
	if p, ok := phaseOf[state]; ok {
		return p
	}
	return def
}

// gc prunes the environment's releases beyond the newest Keep (pinned
// ones and the one serving stay) and deletes their CRs. Postgres keeps the
// rows (pruned_at) for history.
func (r *EnvironmentReconciler) gc(ctx context.Context, envID, ns string) error {
	keep := r.Keep
	if keep <= 0 {
		keep = KeepReleases
	}
	pruned, err := r.Store.PruneReleases(ctx, envID, keep)
	if err != nil {
		return err
	}
	for _, id := range pruned {
		rel := &v1alpha1.Release{}
		rel.Namespace, rel.Name = ns, CRName(id)
		if err := r.Client.Delete(ctx, rel); client.IgnoreNotFound(err) != nil {
			return err
		}
		releasesPrunedTotal.Inc()
	}
	return nil
}

// route makes the environment's HTTPRoute (and its team's ReferenceGrant to
// the edge Service) when it serves an SPA under a Gateway domain, and
// removes the route otherwise.
func (r *EnvironmentReconciler) route(ctx context.Context, env *v1alpha1.Environment, serving bool) error {
	if !r.Gateway.Enabled {
		return nil
	}
	var cfg v1alpha1.PloydConfig
	if err := r.Client.Get(ctx, types.NamespacedName{Name: PloydConfigName}, &cfg); client.IgnoreNotFound(err) != nil {
		return err
	}
	doms := domains(&cfg)
	hosts := routeHostnames(env.Spec.Hostnames, doms)
	if !serving || len(hosts) == 0 {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(HTTPRouteGVK)
		u.SetNamespace(env.Namespace)
		u.SetName(env.Name)
		return client.IgnoreNotFound(r.Client.Delete(ctx, u))
	}
	if err := applyUnstructured(ctx, r.Client,
		referenceGrantObject(r.Gateway, env.Namespace, env.Labels[v1alpha1.LabelTeam])); err != nil {
		return err
	}
	u := httpRouteObject(r.Gateway, env, hosts, doms)
	t := true
	u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Environment",
		Name: env.Name, UID: env.UID, Controller: &t, BlockOwnerDeletion: &t}})
	return applyUnstructured(ctx, r.Client, u)
}

// PloydConfigReconciler owns the install-wide objects WP-08 adds: the
// shared Gateway "ployd", its HTTP-to-HTTPS redirect and the wildcard
// Certificate "ployd-wildcard" for the main (and preview) domain.
type PloydConfigReconciler struct {
	Client  client.Client
	Gateway GatewayConfig
}

// Reconcile implements reconcile.Reconciler.
func (r *PloydConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != PloydConfigName {
		return ctrl.Result{}, nil
	}
	var cfg v1alpha1.PloydConfig
	if err := r.Client.Get(ctx, req.NamespacedName, &cfg); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if paused(cfg.Annotations) {
		return ctrl.Result{}, nil
	}
	doms := domains(&cfg)
	switch {
	case !r.Gateway.Enabled:
		return ctrl.Result{}, setReady(ctx, r.Client, &cfg, &cfg.Status.Conditions, nil,
			metav1.ConditionTrue, "GatewayDisabled", "the operator does not manage the Gateway")
	case len(doms) == 0:
		return ctrl.Result{}, setReady(ctx, r.Client, &cfg, &cfg.Status.Conditions, nil,
			metav1.ConditionFalse, "NoMainDomain", "no main domain: projects need custom domains and previews are off")
	}
	t := true
	owner := []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "PloydConfig",
		Name: cfg.Name, UID: cfg.UID, Controller: &t, BlockOwnerDeletion: &t}}
	for _, u := range []*unstructured.Unstructured{
		certificateObject(r.Gateway, doms), gatewayObject(r.Gateway, doms), redirectRouteObject(r.Gateway, doms),
	} {
		u.SetOwnerReferences(owner)
		if err := applyUnstructured(ctx, r.Client, u); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, setReady(ctx, r.Client, &cfg, &cfg.Status.Conditions, nil,
		metav1.ConditionTrue, "GatewayApplied", "Gateway "+GatewayName+" and Certificate "+CertificateName+" applied")
}

func cond(status metav1.ConditionStatus, reason, msg string, gen int64) metav1.Condition {
	return metav1.Condition{Type: v1alpha1.ConditionReady, Status: status, Reason: reason, Message: msg, ObservedGeneration: gen}
}

// setReady writes the Ready condition (and observedGeneration) when they
// changed.
func setReady(ctx context.Context, c client.Client, o client.Object, conds *[]metav1.Condition, observed *int64,
	status metav1.ConditionStatus, reason, msg string) error {
	cur := meta.FindStatusCondition(*conds, v1alpha1.ConditionReady)
	gen := o.GetGeneration()
	if cur != nil && cur.Status == status && cur.Reason == reason && cur.Message == msg &&
		cur.ObservedGeneration == gen && (observed == nil || *observed == gen) {
		return nil
	}
	meta.SetStatusCondition(conds, cond(status, reason, msg, gen))
	if observed != nil {
		*observed = gen
	}
	return c.Status().Update(ctx, o)
}

// SetupWithManager registers the four controllers.
func setupControllers(mgr ctrl.Manager, store *Store, p *Projector, cfg Config) error {
	c := mgr.GetClient()
	if err := ctrl.NewControllerManagedBy(mgr).Named("project").For(&v1alpha1.Project{}).
		Complete(&ProjectReconciler{Client: c, Store: store, Projector: p}); err != nil {
		return err
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("release").For(&v1alpha1.Release{}).
		Complete(&ReleaseReconciler{Client: c, Projector: p}); err != nil {
		return err
	}
	envOfRelease := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		rel, ok := o.(*v1alpha1.Release)
		if !ok || rel.Spec.EnvironmentRef.Name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: rel.Namespace, Name: rel.Spec.EnvironmentRef.Name}}}
	})
	allEnvs := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		var l v1alpha1.EnvironmentList
		if err := c.List(ctx, &l); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0, len(l.Items))
		for _, e := range l.Items {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: e.Namespace, Name: e.Name}})
		}
		return out
	})
	envB := ctrl.NewControllerManagedBy(mgr).Named("environment").For(&v1alpha1.Environment{}).
		Watches(&v1alpha1.Release{}, envOfRelease).
		Watches(&v1alpha1.PloydConfig{}, allEnvs)
	cfgB := ctrl.NewControllerManagedBy(mgr).Named("ploydconfig").For(&v1alpha1.PloydConfig{})
	if cfg.Gateway.Enabled {
		envB = envB.Owns(unstructuredOf(HTTPRouteGVK))
		cfgB = cfgB.Owns(unstructuredOf(GatewayGVK)).Owns(unstructuredOf(CertificateGVK)).Owns(unstructuredOf(HTTPRouteGVK))
	}
	if err := envB.Complete(&EnvironmentReconciler{Client: c, Store: store, Projector: p, Gateway: cfg.Gateway,
		Keep: cfg.KeepReleases}); err != nil {
		return err
	}
	return cfgB.Complete(&PloydConfigReconciler{Client: c, Gateway: cfg.Gateway})
}

func unstructuredOf(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u
}
