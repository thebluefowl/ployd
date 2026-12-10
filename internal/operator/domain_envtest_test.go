// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

package operator_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
)

// setVerification writes what ployd-api's DNS check writes.
func setVerification(t *testing.T, id, state string) {
	t.Helper()
	ctx := context.Background()
	err := store.WithTx(ctx, func(r *db.Repos) error {
		if _, err := r.Domains.SetVerification(ctx, id, state, nil, time.Now()); err != nil {
			return err
		}
		_, err := r.Outbox.Enqueue(ctx, "domain", id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func getDomain(ns, id string) (*v1alpha1.Domain, error) {
	var d v1alpha1.Domain
	err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: operator.CRName(id)}, &d)
	return &d, err
}

func domainPhase(ns, id string, want v1alpha1.DomainPhase) func() error {
	return func() error {
		d, err := getDomain(ns, id)
		if err != nil {
			return err
		}
		if d.Status.Phase != want {
			return fmt.Errorf("phase %q (%s), want %s", d.Status.Phase, d.Status.Message, want)
		}
		return nil
	}
}

func absent(gvk interface{ String() string }, get func() error) error {
	if err := get(); err == nil {
		return fmt.Errorf("%s exists", gvk)
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func routeHosts(s seeded) ([]string, []any, error) {
	u, err := getU(operator.HTTPRouteGVK, s.ns(), operator.CRName(s.env.ID))
	if err != nil {
		return nil, nil, err
	}
	hosts, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "hostnames")
	parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
	return hosts, parents, nil
}

// WP-17: Domain, Certificate and ListenerSet rendering. A domain gets a
// Certificate only once verified, a ListenerSet and a place on the
// production route only once that certificate is ready; one that is not
// verified (no TXT record) never gets either.
func TestCustomDomainLifecycle(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "domshop")
	seedSucceededBuild(t, s, false)
	eventually(t, "HTTPRoute", func() error { _, _, err := routeHosts(s); return err })

	var www, notxt db.Domain
	err := store.WithTx(ctx, func(r *db.Repos) error {
		var err error
		if www, err = r.Domains.Create(ctx, db.Domain{ProjectID: s.prj.ID, EnvironmentID: s.env.ID,
			Hostname: "www.domshop.example", OwnershipValue: "ployd-tok"}); err != nil {
			return err
		}
		if notxt, err = r.Domains.Create(ctx, db.Domain{ProjectID: s.prj.ID, EnvironmentID: s.env.ID,
			Hostname: "notxt.domshop.example", OwnershipValue: "ployd-tok"}); err != nil {
			return err
		}
		for _, id := range []string{www.ID, notxt.ID} {
			if _, err := r.Outbox.Enqueue(ctx, "domain", id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "Domain CR pending DNS", domainPhase(s.ns(), www.ID, v1alpha1.DomainPendingDNS))
	d, _ := getDomain(s.ns(), www.ID)
	if d.Spec.Hostname != "www.domshop.example" || d.Spec.OwnershipToken != "ployd-tok" ||
		d.Labels[v1alpha1.LabelDomain] != www.ID || len(d.OwnerReferences) != 1 || d.OwnerReferences[0].Kind != "Environment" {
		t.Fatalf("Domain CR = %+v", d)
	}
	// CNAME found, no TXT: pending ownership, nothing rendered.
	setVerification(t, notxt.ID, "pending_ownership")
	eventually(t, "pending ownership", domainPhase(s.ns(), notxt.ID, v1alpha1.DomainPendingOwnership))

	// Verified: a Certificate, no listener yet, not on the route.
	setVerification(t, www.ID, "verified")
	certName := operator.DomainObjectName("www.domshop.example")
	eventually(t, "Certificate", func() error {
		u, err := getU(operator.CertificateGVK, s.ns(), certName)
		if err != nil {
			return err
		}
		names, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "dnsNames")
		issuer, _, _ := unstructured.NestedString(u.Object, "spec", "issuerRef", "name")
		if !slices.Equal(names, []string{"www.domshop.example"}) || issuer != "ployd-http01" {
			return fmt.Errorf("certificate = %v", u.Object["spec"])
		}
		return nil
	})
	eventually(t, "pending certificate", domainPhase(s.ns(), www.ID, v1alpha1.DomainPendingCertificate))
	if err := absent(operator.ListenerSetGVK, func() error {
		_, err := getU(operator.ListenerSetGVK, s.ns(), certName)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if hosts, _, _ := routeHosts(s); len(hosts) != 1 {
		t.Fatalf("route before the certificate: %v", hosts)
	}

	// cert-manager reports the certificate ready.
	u, err := getU(operator.CertificateGVK, s.ns(), certName)
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": "True",
		"reason": "Ready", "message": "issued", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}}, "status", "conditions")
	if err := k8sClient.Status().Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	eventually(t, "ListenerSet", func() error {
		u, err := getU(operator.ListenerSetGVK, s.ns(), certName)
		if err != nil {
			return err
		}
		ls, _, _ := unstructured.NestedSlice(u.Object, "spec", "listeners")
		l := ls[0].(map[string]any)
		gw, _, _ := unstructured.NestedString(u.Object, "spec", "parentRef", "name")
		if l["hostname"] != "www.domshop.example" || l["protocol"] != "HTTPS" || gw != operator.GatewayName {
			return fmt.Errorf("listenerset = %v", u.Object["spec"])
		}
		return nil
	})
	eventually(t, "active", domainPhase(s.ns(), www.ID, v1alpha1.DomainActive))
	eventually(t, "the hostname on the production route", func() error {
		hosts, parents, err := routeHosts(s)
		if err != nil {
			return err
		}
		if !slices.Equal(hosts, []string{"domshop." + mainDomain, "www.domshop.example"}) || len(parents) != 2 ||
			parents[1].(map[string]any)["kind"] != "ListenerSet" || parents[1].(map[string]any)["name"] != certName {
			return fmt.Errorf("hosts %v parents %v", hosts, parents)
		}
		return nil
	})
	var tls string
	if err := store.Pool.QueryRow(ctx, `SELECT tls_state FROM domains WHERE id = $1`, www.ID).Scan(&tls); err != nil || tls != "issued" {
		t.Fatalf("tls_state = %q %v", tls, err)
	}
	rows, err := store.Pool.Query(ctx, `SELECT seq, id, type, occurred_at, team_id, project_id, environment_id, actor,
		trigger, data FROM events WHERE type = 'domain.activated' AND project_id = $1`, s.prj.ID)
	if err != nil {
		t.Fatal(err)
	}
	var evs []db.Event
	for rows.Next() {
		var e db.Event
		if err := rows.Scan(&e.Seq, &e.ID, &e.Type, &e.OccurredAt, &e.TeamID, &e.ProjectID, &e.EnvironmentID, &e.Actor,
			&e.Trigger, &e.Data); err != nil {
			t.Fatal(err)
		}
		evs = append(evs, e)
	}
	if len(evs) != 1 {
		t.Fatalf("%d domain.activated events", len(evs))
	}
	validateEvent(t, evs[0])

	// The domain without its TXT record still has nothing.
	notxtName := operator.DomainObjectName("notxt.domshop.example")
	for _, gvk := range []interface{ String() string }{operator.CertificateGVK, operator.ListenerSetGVK} {
		g := operator.CertificateGVK
		if gvk == operator.ListenerSetGVK {
			g = operator.ListenerSetGVK
		}
		if err := absent(gvk, func() error { _, err := getU(g, s.ns(), notxtName); return err }); err != nil {
			t.Fatal(err)
		}
	}

	// DNS moves away: off the route, listener and certificate gone.
	setVerification(t, www.ID, "error")
	eventually(t, "failed domain off the route", func() error {
		hosts, _, err := routeHosts(s)
		if err != nil {
			return err
		}
		if len(hosts) != 1 {
			return fmt.Errorf("hosts %v", hosts)
		}
		if err := absent(operator.ListenerSetGVK, func() error { _, err := getU(operator.ListenerSetGVK, s.ns(), certName); return err }); err != nil {
			return err
		}
		return absent(operator.CertificateGVK, func() error { _, err := getU(operator.CertificateGVK, s.ns(), certName); return err })
	})
	eventually(t, "error phase", domainPhase(s.ns(), www.ID, v1alpha1.DomainError))

	// Deleted in Postgres: the CR goes.
	err = store.WithTx(ctx, func(r *db.Repos) error {
		if err := r.Domains.Delete(ctx, www.ID); err != nil {
			return err
		}
		_, err := r.Outbox.Enqueue(ctx, "domain", www.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "Domain CR deleted", func() error {
		return absent(v1alpha1.GroupVersion, func() error { _, err := getDomain(s.ns(), www.ID); return err })
	})
}
