// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"errors"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/operator/workload/helm"
	"github.com/thebluefowl/ployd/internal/operator/workload/manifests"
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
	case w.Worker != nil && w.Worker.Image != "":
		status, reason, msg = metav1.ConditionTrue, "ImageRecorded", w.Worker.Image
	case w.Image != nil && w.Image.Image != "":
		status, reason, msg = metav1.ConditionTrue, "ImageRecorded", w.Image.Image
	case bundleOf(&rel) != nil:
		status, reason, msg = metav1.ConditionTrue, "BundleRecorded", bundleOf(&rel).BundleKey
	case w.Stateful != nil && w.Stateful.Image != "":
		status, reason, msg = metav1.ConditionTrue, "ImageRecorded", w.Stateful.Image
	}
	return ctrl.Result{}, setReady(ctx, r.Client, &rel, &rel.Status.Conditions, nil, status, reason, msg)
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
	// The redirect route lives in the control-plane namespace, which the
	// hostname-less HTTP listener admits only with this label.
	ns := &unstructured.Unstructured{}
	ns.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"})
	ns.SetName(r.Gateway.Namespace)
	ns.SetLabels(map[string]string{v1alpha1.LabelHTTPRoutes: "true"})
	if err := applyUnstructured(ctx, r.Client, ns); err != nil {
		return ctrl.Result{}, err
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
	envB = envB.Owns(&appsv1.Deployment{}).Owns(&appsv1.StatefulSet{}).Owns(&corev1.Service{}).Owns(&autoscalingv2.HorizontalPodAutoscaler{})
	if cfg.Gateway.Enabled {
		envB = envB.Owns(unstructuredOf(HTTPRouteGVK))
		cfgB = cfgB.Owns(unstructuredOf(GatewayGVK)).Owns(unstructuredOf(CertificateGVK)).Owns(unstructuredOf(HTTPRouteGVK))
	}
	nodeServer := cfg.Workloads.NodeServer
	if nodeServer.EdgeService == "" {
		// Static mounts (Next.js assets) go to the same edge as SPAs.
		nodeServer.EdgeNamespace, nodeServer.EdgeService, nodeServer.EdgePort =
			cfg.Gateway.Namespace, cfg.Gateway.EdgeService, cfg.Gateway.EdgePort
	}
	drivers, err := workload.NewRegistry(
		workload.SPA{EdgeNamespace: cfg.Gateway.Namespace, EdgeService: cfg.Gateway.EdgeService, EdgePort: cfg.Gateway.EdgePort},
		nodeServer,
		workload.Worker{DefaultGraceSeconds: nodeServer.DefaultGraceSeconds, CPURequest: nodeServer.CPURequest,
			CrashLoopRestarts: nodeServer.CrashLoopRestarts},
		workload.Image{NodeServer: nodeServer},
		manifests.Driver{CrashLoopRestarts: nodeServer.CrashLoopRestarts},
		helm.New(nodeServer.CrashLoopRestarts),
		workload.Stateful{NodeServer: nodeServer},
	)
	if err != nil {
		return err
	}
	domB := ctrl.NewControllerManagedBy(mgr).Named("domain").For(&v1alpha1.Domain{})
	if cfg.Gateway.Enabled {
		domB = domB.Owns(unstructuredOf(CertificateGVK))
	}
	if err := domB.Complete(&DomainReconciler{Client: c, Store: store, Projector: p, Gateway: cfg.Gateway}); err != nil {
		return err
	}
	if err := envB.Complete(&EnvironmentReconciler{Client: c, Reader: mgr.GetAPIReader(), Store: store, Projector: p,
		Gateway: cfg.Gateway, Drivers: drivers, Workloads: cfg.Workloads, Keep: cfg.KeepReleases}); err != nil {
		return err
	}
	return cfgB.Complete(&PloydConfigReconciler{Client: c, Gateway: cfg.Gateway})
}

func unstructuredOf(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u
}
