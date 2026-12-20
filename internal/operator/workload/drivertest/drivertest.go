// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package drivertest is the conformance suite every workload driver runs
// (spa, node-server, worker and image today; stateful and the rest later): call
// Run from the driver's own test with an Input that renders.
package drivertest

import (
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// Case is one driver under test.
type Case struct {
	Driver workload.Driver
	// Input must render (a release of the driver's type, with a Route).
	Input workload.Input
	// Headless is a driver that takes no traffic (worker): it renders no
	// Service or HTTPRoute even with a Route, and has no Endpoints.
	Headless bool
}

// Run checks the driver contract:
//
//   - Type matches the release's workload type, and Render is deterministic;
//   - every object carries the shared labels (team, project, environment,
//     managed-by), and every object in the environment's namespace is of a
//     kind listed in Kinds, so the operator can garbage-collect it;
//   - without a Route nothing routes (no HTTPRoute);
//   - every Endpoint in the environment's namespace is a rendered Service;
//   - Ready never panics on missing live objects and never reports Ready
//     and Failed at once;
//   - a Sleeper's Sleep leaves no running pods and is idempotent, and Wake
//     brings one back.
func Run(t *testing.T, c Case) {
	t.Helper()
	d, in := c.Driver, c.Input
	if in.Release == nil || in.Release.Spec.Workload.Type != d.Type() {
		t.Fatalf("drivertest: the input's release must be of type %q", d.Type())
	}
	ns := in.Environment.Namespace

	t.Run("deterministic", func(t *testing.T) {
		a, err := d.Render(in)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := d.Render(in)
		if !reflect.DeepEqual(a, b) {
			t.Fatal("Render is not deterministic")
		}
		if len(a) == 0 {
			t.Fatal("Render returned nothing for an input with a route")
		}
	})

	t.Run("labels and kinds", func(t *testing.T) {
		objs, _ := d.Render(in)
		kinds := map[string]bool{}
		for _, k := range d.Kinds() {
			kinds[kindOf(k)] = true
		}
		for _, o := range objs {
			l := o.GetLabels()
			if l[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByValue || l[v1alpha1.LabelTeam] != in.TeamID {
				t.Errorf("%s %s: labels %v lack managed-by or team", kindOf(o), o.GetName(), l)
			}
			if o.GetNamespace() != ns {
				continue
			}
			if l[v1alpha1.LabelProject] != in.ProjectID || l[v1alpha1.LabelEnvironment] != in.Environment.Spec.ID {
				t.Errorf("%s %s: labels %v lack project or environment", kindOf(o), o.GetName(), l)
			}
			if !kinds[kindOf(o)] {
				t.Errorf("%s %s is in the environment's namespace but not in Kinds()", kindOf(o), o.GetName())
			}
		}
	})

	t.Run("no route without Route", func(t *testing.T) {
		in2 := in
		in2.Route = nil
		objs, err := d.Render(in2)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			if kindOf(o) == workload.HTTPRouteGVK.Kind {
				t.Fatalf("rendered HTTPRoute %s without a Route", o.GetName())
			}
		}
	})

	t.Run("endpoints", func(t *testing.T) {
		objs, _ := d.Render(in)
		eps := d.Endpoints(in)
		if c.Headless {
			for _, o := range objs {
				if k := kindOf(o); k == "Service" || k == workload.HTTPRouteGVK.Kind {
					t.Errorf("headless driver rendered %s %s", k, o.GetName())
				}
			}
			if len(eps) != 0 {
				t.Fatalf("headless driver has endpoints %v", eps)
			}
			return
		}
		if len(eps) == 0 {
			t.Fatal("no endpoints")
		}
		for _, e := range eps {
			if e.Namespace != ns {
				continue
			}
			found := false
			for _, o := range objs {
				found = found || (kindOf(o) == "Service" && o.GetName() == e.Name)
			}
			if !found {
				t.Errorf("endpoint %s/%s is not a rendered Service", e.Namespace, e.Name)
			}
		}
	})

	t.Run("ready on nothing", func(t *testing.T) {
		r := d.Ready(in, workload.Live{})
		if r.Ready && r.Failed {
			t.Fatal("Ready and Failed at once")
		}
	})

	s, ok := d.(workload.Sleeper)
	if !ok {
		return
	}
	t.Run("sleep and wake", func(t *testing.T) {
		objs, _ := d.Render(in)
		asleep := s.Sleep(objs)
		if n := replicas(asleep); n != 0 {
			t.Fatalf("asleep: %d replicas", n)
		}
		again := s.Sleep(asleep)
		if !reflect.DeepEqual(asleep, again) {
			t.Fatal("Sleep is not idempotent")
		}
		kinds := map[string]bool{}
		for _, k := range d.Kinds() {
			kinds[kindOf(k)] = true
		}
		for _, o := range asleep {
			if o.GetNamespace() == ns && !kinds[kindOf(o)] {
				t.Errorf("Sleep added %s", kindOf(o))
			}
		}
		if n := replicas(s.Wake(asleep)); n < 1 {
			t.Fatalf("awake: %d replicas", n)
		}
	})
}

func replicas(objs []client.Object) int32 {
	var n int32
	for _, o := range objs {
		var r *int32
		switch d := o.(type) {
		case *appsv1.Deployment:
			r = d.Spec.Replicas
		case *appsv1.StatefulSet:
			r = d.Spec.Replicas
		default:
			continue
		}
		if r == nil {
			n++
		} else {
			n += *r
		}
	}
	return n
}

func kindOf(o client.Object) string {
	if u, ok := o.(*unstructured.Unstructured); ok {
		return u.GetKind()
	}
	if k := o.GetObjectKind().GroupVersionKind().Kind; k != "" {
		return k
	}
	t := reflect.TypeOf(o)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Name()
}
