// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package workload is ployd-operator's workload driver contract (main.md
// "Extensibility"): each Release workload type is a compiled-in driver that
// turns a Release into Kubernetes objects and reads their readiness back.
// Everything else (Postgres projection, deploy/rollback by re-pointing,
// events, garbage collection, secrets) stays generic in the operator.
//
// A driver is pure: it renders objects from an Input and judges readiness
// from live objects the operator hands it. It never talks to the API server
// or Postgres, which keeps every driver unit-testable with the shared
// conformance suite in workload/drivertest.
//
// v1 drivers: spa (no pods; an HTTPRoute to ployd-edge) and node-server
// (Deployment, Service, HTTPRoute, HPA; scale-to-zero for previews); WP-29
// adds worker (a Deployment with no port), image (node-server's objects
// for a prebuilt image) and stateful (a StatefulSet with volumes). Sidecars
// (sidecars.go) are not a driver: the drivers with a pod add a release's
// extra containers to it.
package workload

import (
	"context"
	"fmt"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// Driver is one workload type.
type Driver interface {
	// Type is the Release workload discriminator the driver handles.
	Type() v1alpha1.WorkloadType
	// Render returns every object the environment needs to run the release,
	// fully specified (labels included) for server-side apply. Objects in the
	// environment's namespace are owned by the Environment; the operator sets
	// the owner reference. Objects the driver does not return but rendered
	// before (Kinds) are deleted.
	Render(in Input) ([]client.Object, error)
	// Kinds lists, as empty objects, every kind Render may return in the
	// environment's namespace, so the operator can delete ones no longer
	// rendered (an HPA once a preview sleeps, a route with no hostname).
	Kinds() []client.Object
	// Ready judges the rollout of in.Release from live objects (what Render
	// returned, read back, plus the pods of the environment).
	Ready(in Input, live Live) Readiness
	// Endpoints are the Services traffic for the environment goes to.
	Endpoints(in Input) []Endpoint
}

// Pruner is implemented by drivers whose objects have names of their own
// (manifests, helm), so the operator cannot find the ones a newer release
// dropped by name: it deletes objects of these kinds that carry the
// environment and bundle labels and are not in the new render.
type Pruner interface {
	PruneKinds() []client.Object
}

// Sleeper is implemented by drivers that can scale to zero (previews).
// Sleep and Wake transform rendered objects; they never add or remove an
// object kind the driver does not list in Kinds.
type Sleeper interface {
	// Sleep scales the rendered objects to zero pods.
	Sleep(objs []client.Object) []client.Object
	// Wake scales them back to one pod (the caller renders again after it).
	Wake(objs []client.Object) []client.Object
}

// Input is everything a driver needs to render one environment.
type Input struct {
	Environment *v1alpha1.Environment
	Release     *v1alpha1.Release
	// TeamID, ProjectID label every object.
	TeamID    string
	ProjectID string
	// MemoryMiB per pod (Project.spec.runtimeMemoryMiB).
	MemoryMiB int32
	// EnvSecret names the per-Environment Secret with runtime env, "" for
	// none. EnvHash changes when its content does; pods roll on a change.
	EnvSecret string
	EnvHash   string
	// ExternalSecret names the Secret External Secrets Operator fills from
	// the environment's external variables (WP-28), "" for none;
	// ExternalHash is the hash of its data.
	ExternalSecret string
	ExternalHash   string
	// Scaling is the replica policy for this environment.
	Scaling Scaling
	// Route is how the environment's hostnames reach it; nil means no route
	// (the Gateway is not managed, or no hostname is under a Gateway domain).
	Route *Route
	// RolloutTimeoutSeconds is the Deployment progress deadline.
	RolloutTimeoutSeconds int32
	// Features are per-release switches later packages turn on.
	Features Features
	// Bundle is the release's manifest bundle (workload types manifests and
	// helm), read from object storage by the operator.
	Bundle []byte

	// Storage is what a stateful workload's volumes are made with.
	Storage Storage
}

// Storage is the install's and the team's say over persistent volumes.
type Storage struct {
	// Class is the StorageClass (PloydConfig spec.storageClass); "" uses
	// the cluster's default.
	Class string
	// Quota is the team's storage quota (requests.storage) as a Kubernetes
	// quantity, "" for none: a volume is never made larger than it.
	Quota string
}

// Scaling is the replica policy. Production uses an HPA between Min and Max;
// previews run one pod and sleep at zero.
type Scaling struct {
	Min int32
	Max int32
	// HPA is false for previews and for apps that must run one pod (SQLite).
	HPA bool
	// TargetCPUPercent is the HPA's average CPU utilisation target.
	TargetCPUPercent int32
}

// Features are extension points: a field is a switch another work package
// turns on; v1 leaves them off.
type Features struct {
	// SQLite (WP-21): the app keeps a SQLite file, so it runs exactly one pod
	// and gets no HPA.
	SQLite bool
	// PreDeploy is the release's pre-deploy command, for a SQLite app: it
	// runs as an init container of the new pod on the restored file (empty
	// for none, and for a rollback).
	PreDeploy string
}

// Route attaches the environment's hostnames to the shared Gateway.
type Route struct {
	Hostnames []string
	Parents   []ParentRef
}

// ParentRef is one Gateway listener a route attaches to.
type ParentRef struct {
	// Kind is "Gateway" when empty, or "ListenerSet" (a custom domain's
	// listener, WP-17).
	Kind string
	// Namespace is "" for the route's own namespace.
	Namespace   string
	Name        string
	SectionName string
}

// Live is what the operator read back for an environment.
type Live struct {
	// Objects are the live copies of what Render returned (same order, nil
	// for one not found).
	Objects []client.Object
	// Pods are the environment's pods.
	Pods []client.Object
}

// Readiness is a driver's verdict on a rollout.
type Readiness struct {
	// Ready: the release serves (for a sleeping preview: it is scaled to
	// zero and would serve on wake).
	Ready bool
	// Failed: the rollout cannot finish on its own; Reason is one of
	// deploy.failed's reasons (readiness_timeout, crash_loop, error).
	Failed  bool
	Reason  string
	Message string
	// ReadyReplicas of the new release.
	ReadyReplicas int32
}

// Endpoint is a Service that receives the environment's traffic.
type Endpoint struct {
	Namespace string
	Name      string
	Port      int32
}

// Hooks are deploy-time extension points.
type Hooks struct {
	// PreDeploy (WP-30) runs once on a new release before traffic switches;
	// done=false means "not yet, reconcile again". Nil is a no-op. A
	// *PreDeployError fails the deploy (the previous release keeps
	// serving); any other error is retried.
	PreDeploy func(ctx context.Context, in Input) (done bool, err error)
}

// PreDeployError is a pre-deploy command that failed or timed out: the
// deploy fails with reason pre_deploy_failed and is not retried.
type PreDeployError struct {
	Message string
}

func (e *PreDeployError) Error() string { return "pre-deploy command: " + e.Message }

// RunPreDeploy runs the pre-deploy hook, a no-op when unset.
func (h Hooks) RunPreDeploy(ctx context.Context, in Input) (bool, error) {
	if h.PreDeploy == nil {
		return true, nil
	}
	return h.PreDeploy(ctx, in)
}

// Registry maps workload types to drivers.
type Registry map[v1alpha1.WorkloadType]Driver

// NewRegistry returns a registry of drivers; two for one type is an error.
func NewRegistry(ds ...Driver) (Registry, error) {
	r := Registry{}
	for _, d := range ds {
		if _, dup := r[d.Type()]; dup {
			return nil, fmt.Errorf("workload: two drivers for %q", d.Type())
		}
		r[d.Type()] = d
	}
	return r, nil
}

// For returns the driver of a workload type.
func (r Registry) For(t v1alpha1.WorkloadType) (Driver, bool) {
	d, ok := r[t]
	return d, ok
}

// Types lists the registered types, sorted.
func (r Registry) Types() []v1alpha1.WorkloadType {
	out := make([]v1alpha1.WorkloadType, 0, len(r))
	for t := range r {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// Labels is the label set of an object of the environment (shared
// contracts); release "" leaves the release label out.
func Labels(in Input, release string) map[string]string {
	l := map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}
	for k, v := range map[string]string{
		v1alpha1.LabelTeam: in.TeamID, v1alpha1.LabelProject: in.ProjectID,
		v1alpha1.LabelEnvironment: in.Environment.Spec.ID, v1alpha1.LabelRelease: release,
	} {
		if v != "" {
			l[k] = v
		}
	}
	return l
}
