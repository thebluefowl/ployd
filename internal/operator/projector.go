// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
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
}

// Apply projects one outbox kind ("project", "environment", "release").
// An unknown kind is an error the caller logs and drops.
func (p *Projector) Apply(ctx context.Context, kind, id string) error {
	switch kind {
	case "project":
		return p.ApplyProject(ctx, id)
	case "environment":
		return p.ApplyEnvironment(ctx, id)
	case "release":
		return p.ApplyRelease(ctx, id)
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

// ensureNamespace creates the team's namespace, ployd-t-<team-slug>.
func (p *Projector) ensureNamespace(ctx context.Context, row ProjectRow) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: row.Namespace, Labels: labels(row.TeamID, "", "", "")}}
	return p.apply(ctx, ns, nil)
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
		spec.Workload.NodeServer = &v1alpha1.NodeServerWorkload{Image: deref(rel.ImageDigest)}
	}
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
