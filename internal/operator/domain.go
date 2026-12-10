// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
)

// Custom domains (WP-17). ployd-api's DNS check writes a domain's
// verification to Postgres with an outbox row; the projector mirrors it
// into the Domain CR (owned by its Environment). The Domain controller then,
// for a verified domain only:
//
//  1. applies a cert-manager Certificate for the hostname (HTTP-01 through
//     the Gateway's hostname-less HTTP listener, from the issuer in
//     GatewayConfig.DomainIssuer);
//  2. once the certificate is Ready, applies a ListenerSet with one HTTPS
//     listener for the hostname, attached to the shared Gateway (so the
//     Gateway's own 64-listener limit does not bound custom domains), and
//     marks the domain issued in Postgres, writing domain.activated;
//  3. re-projects the Environment, whose hostnames now include the domain:
//     its HTTPRoute attaches the hostname to that ListenerSet (routeFor).
//
// A domain that is not (or no longer) verified has neither object, so it
// never gets a certificate or a route.

// ListenerSetGVK is Gateway API's ListenerSet (v1.6, experimental channel,
// what Envoy Gateway v1.10 bundles).
var ListenerSetGVK = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "ListenerSet"}

// domainListener is the section name of a domain's HTTPS listener.
const domainListener = "https"

// DomainObjectName names a hostname's Certificate and ListenerSet (and,
// with "-tls", its Secret) in the team namespace. It depends on the
// hostname alone, so an Environment's route can name the ListenerSet of
// each of its hostnames.
func DomainObjectName(host string) string {
	sum := sha256.Sum256([]byte(host))
	return "domain-" + hex.EncodeToString(sum[:])[:16]
}

// DomainRow is a domain as the operator projects it.
type DomainRow struct {
	ID                string  `db:"id"`
	ProjectID         string  `db:"project_id"`
	EnvironmentID     string  `db:"environment_id"`
	Hostname          string  `db:"hostname"`
	VerificationState string  `db:"verification_state"`
	TLSState          string  `db:"tls_state"`
	OwnershipValue    string  `db:"ownership_value"`
	Message           *string `db:"message"`
}

const domainSelect = `SELECT id, project_id, environment_id, hostname, verification_state, tls_state,
	ownership_value, message FROM domains`

// Domain returns the domain row id.
func (s *Store) Domain(ctx context.Context, id string) (DomainRow, error) {
	return get[DomainRow](ctx, s.DB.Pool, domainSelect+` WHERE id = $1`, id)
}

// DomainIDs lists every domain (the full resync).
func (s *Store) DomainIDs(ctx context.Context) ([]string, error) {
	return ids(ctx, s.DB.Pool, `SELECT id FROM domains ORDER BY id`)
}

// MarkDomainIssued records that a verified domain's certificate is ready
// and its listener attached, writing domain.activated once.
func (s *Store) MarkDomainIssued(ctx context.Context, d DomainRow, teamID string) (bool, error) {
	wrote := false
	err := pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE domains SET tls_state = 'issued'
			WHERE id = $1 AND verification_state = 'verified' AND tls_state <> 'issued'`, d.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO events (id, type, team_id, project_id, environment_id, actor, data)
			VALUES ($1, 'domain.activated', $2, $3, $4, $5, $6)`, db.NewID(db.PrefixEvent), teamID, d.ProjectID,
			d.EnvironmentID, db.EventActor{Type: "system", Name: "ployd-operator"},
			map[string]any{"domainId": d.ID, "hostname": d.Hostname}); err != nil {
			return fmt.Errorf("insert domain.activated: %w", err)
		}
		wrote = true
		return nil
	})
	return wrote, err
}

// verificationOf maps domains.verification_state to the CR's enum.
func verificationOf(state string) v1alpha1.DomainVerification {
	switch state {
	case "pending_ownership":
		return v1alpha1.VerificationPendingOwnership
	case "verified":
		return v1alpha1.VerificationVerified
	case "error":
		return v1alpha1.VerificationFailed
	}
	return v1alpha1.VerificationPendingDNS
}

// ApplyDomain projects a domain (and its environment and project). A
// deleted domain, or one of a deleted environment, has no CR.
func (p *Projector) ApplyDomain(ctx context.Context, id string) error {
	row, err := p.Store.Domain(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return p.deleteAll(ctx, &v1alpha1.DomainList{}, v1alpha1.LabelDomain, id)
	}
	if err != nil {
		return err
	}
	env, err := p.Store.Environment(ctx, row.EnvironmentID)
	if errors.Is(err, ErrNotFound) || (err == nil && env.State == "deleted") {
		return p.deleteAll(ctx, &v1alpha1.DomainList{}, v1alpha1.LabelDomain, id)
	}
	if err != nil {
		return err
	}
	prj, err := p.Store.Project(ctx, row.ProjectID)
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
	l := labels(prj.TeamID, prj.ID, env.ID, "")
	l[v1alpha1.LabelDomain] = row.ID
	want := &v1alpha1.Domain{
		ObjectMeta: metav1.ObjectMeta{Namespace: prj.Namespace, Name: CRName(row.ID), Labels: l},
		Spec: v1alpha1.DomainSpec{ID: row.ID, ProjectRef: v1alpha1.ObjectRef{Name: prj.Slug},
			EnvironmentRef: v1alpha1.ObjectRef{Name: CRName(env.ID)}, Hostname: row.Hostname,
			OwnershipToken: row.OwnershipValue, Verification: verificationOf(row.VerificationState),
			VerificationMessage: deref(row.Message)},
	}
	return p.apply(ctx, want, envCR)
}

// domainCertificate is the hostname's Certificate.
func domainCertificate(gc GatewayConfig, d *v1alpha1.Domain) *unstructured.Unstructured {
	name := DomainObjectName(d.Spec.Hostname)
	issuer, kind := gc.DomainIssuer, gc.DomainIssuerKind
	if issuer == "" {
		issuer, kind = gc.Issuer, gc.IssuerKind
	}
	if kind == "" {
		kind = "ClusterIssuer"
	}
	return obj(CertificateGVK, d.Namespace, name, domainLabels(d), map[string]any{
		"secretName": name + "-tls",
		"dnsNames":   []any{d.Spec.Hostname},
		"issuerRef":  map[string]any{"group": "cert-manager.io", "kind": kind, "name": issuer},
		"privateKey": map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always"},
	})
}

// domainListenerSet attaches the hostname's HTTPS listener to the shared
// Gateway; only routes of the team namespace attach to it.
func domainListenerSet(gc GatewayConfig, d *v1alpha1.Domain) *unstructured.Unstructured {
	name := DomainObjectName(d.Spec.Hostname)
	return obj(ListenerSetGVK, d.Namespace, name, domainLabels(d), map[string]any{
		"parentRef": map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway",
			"namespace": gc.Namespace, "name": GatewayName},
		"listeners": []any{map[string]any{
			"name": domainListener, "protocol": "HTTPS", "port": int64(443), "hostname": d.Spec.Hostname,
			"tls": map[string]any{"mode": "Terminate", "certificateRefs": []any{
				map[string]any{"group": "", "kind": "Secret", "name": name + "-tls"},
			}},
			"allowedRoutes": map[string]any{
				"namespaces": map[string]any{"from": "Same"},
				"kinds":      []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute"}},
			},
		}},
	})
}

func domainLabels(d *v1alpha1.Domain) map[string]string {
	l := map[string]string{}
	for _, k := range []string{v1alpha1.LabelTeam, v1alpha1.LabelProject, v1alpha1.LabelEnvironment, v1alpha1.LabelDomain} {
		if v := d.Labels[k]; v != "" {
			l[k] = v
		}
	}
	l[v1alpha1.LabelManagedBy] = v1alpha1.ManagedByValue
	return l
}

// DomainReconciler keeps a Domain CR equal to Postgres and gives a
// verified one its certificate and listener.
type DomainReconciler struct {
	Client    client.Client
	Store     *Store
	Projector *Projector
	Gateway   GatewayConfig
}

// domainRecheck is how often a domain waiting for its certificate is
// looked at again (Certificate events also wake it).
const domainRecheck = 15 * time.Second

// domainResync re-applies an active domain's objects (a ListenerSet edited
// by hand is put back; the operator does not watch ListenerSets, so it
// starts on installs whose Gateway API lacks them).
const domainResync = 10 * time.Minute

// Reconcile implements reconcile.Reconciler.
func (r *DomainReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var dom v1alpha1.Domain
	err := r.Client.Get(ctx, req.NamespacedName, &dom)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if err == nil && paused(dom.Annotations) {
		return ctrl.Result{}, nil
	}
	if err := r.Projector.ApplyDomain(ctx, IDFromCRName(req.Name)); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Client.Get(ctx, req.NamespacedName, &dom); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if dom.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	phase, msg, requeue, err := r.attach(ctx, &dom)
	if err != nil {
		return ctrl.Result{}, err
	}
	status := metav1.ConditionFalse
	if phase == v1alpha1.DomainActive {
		status = metav1.ConditionTrue
	}
	if dom.Status.Phase != phase || dom.Status.Message != msg {
		dom.Status.Phase, dom.Status.Message = phase, msg
		now := metav1.Now()
		dom.Status.LastCheckTime = &now
		if err := r.Client.Status().Update(ctx, &dom); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := setReady(ctx, r.Client, &dom, &dom.Status.Conditions, nil, status, string(phase), msg); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// attach makes the certificate and listener match the domain's
// verification and reports the phase.
func (r *DomainReconciler) attach(ctx context.Context, dom *v1alpha1.Domain) (v1alpha1.DomainPhase, string, time.Duration, error) {
	cert, ls := domainCertificate(r.Gateway, dom), domainListenerSet(r.Gateway, dom)
	if dom.Spec.Verification != v1alpha1.VerificationVerified || !r.Gateway.Enabled {
		if err := deleteIfOwned(ctx, r.Client, ls, dom); err != nil {
			return "", "", 0, err
		}
		if err := deleteIfOwned(ctx, r.Client, cert, dom); err != nil {
			return "", "", 0, err
		}
		switch {
		case !r.Gateway.Enabled:
			return v1alpha1.DomainError, "the operator does not manage the Gateway", 0, nil
		case dom.Spec.Verification == v1alpha1.VerificationFailed:
			return v1alpha1.DomainError, dom.Spec.VerificationMessage, 0, nil
		case dom.Spec.Verification == v1alpha1.VerificationPendingOwnership:
			return v1alpha1.DomainPendingOwnership, dom.Spec.VerificationMessage, 0, nil
		}
		return v1alpha1.DomainPendingDNS, dom.Spec.VerificationMessage, 0, nil
	}
	if err := r.applyOwned(ctx, cert, dom); err != nil {
		return "", "", 0, err
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(CertificateGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(cert), live); err != nil {
		return "", "", 0, err
	}
	if ok, why := certificateReady(live); !ok {
		if err := deleteIfOwned(ctx, r.Client, ls, dom); err != nil {
			return "", "", 0, err
		}
		return v1alpha1.DomainPendingCertificate, why, domainRecheck, nil
	}
	if err := r.applyOwned(ctx, ls, dom); err != nil {
		return "", "", 0, err
	}
	row, err := r.Store.Domain(ctx, dom.Spec.ID)
	if errors.Is(err, ErrNotFound) {
		return v1alpha1.DomainPendingDNS, "deleted", 0, nil
	}
	if err != nil {
		return "", "", 0, err
	}
	if row.VerificationState != "verified" {
		// The check failed since the CR was projected: its outbox row
		// brings the CR up to date.
		return v1alpha1.DomainPendingCertificate, "re-checking", domainRecheck, nil
	}
	if _, err := r.Store.MarkDomainIssued(ctx, row, dom.Labels[v1alpha1.LabelTeam]); err != nil {
		return "", "", 0, err
	}
	// The environment's hostnames now include the domain.
	if err := r.Projector.ApplyEnvironment(ctx, row.EnvironmentID); err != nil {
		return "", "", 0, err
	}
	return v1alpha1.DomainActive, "", domainResync, nil
}

func (r *DomainReconciler) applyOwned(ctx context.Context, u *unstructured.Unstructured, dom *v1alpha1.Domain) error {
	t := true
	u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Domain",
		Name: dom.Name, UID: dom.UID, Controller: &t, BlockOwnerDeletion: &t}})
	return applyUnstructured(ctx, r.Client, u)
}

// deleteIfOwned deletes u when it exists and dom controls it.
func deleteIfOwned(ctx context.Context, c client.Client, u *unstructured.Unstructured, dom *v1alpha1.Domain) error {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(u.GroupVersionKind())
	if err := c.Get(ctx, client.ObjectKeyFromObject(u), live); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	if ref := metav1.GetControllerOf(live); ref == nil || ref.UID != dom.UID {
		return nil
	}
	return client.IgnoreNotFound(c.Delete(ctx, live))
}

// certificateReady reads cert-manager's Ready condition.
func certificateReady(u *unstructured.Unstructured) (bool, string) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != "Ready" {
			continue
		}
		msg, _ := m["message"].(string)
		return m["status"] == "True", msg
	}
	return false, "waiting for the certificate"
}
