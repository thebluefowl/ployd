// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// fakeCluster plays the kubelet and the CNI for the NetworkPolicy check: a
// server pod becomes ready at once; a client pod finishes with the outcome
// a real probe would see, given whether a NetworkPolicy exists in its
// namespace and whether the simulated CNI enforces it.
type fakeCluster struct {
	enforces    bool
	podNetBroke bool
	serverFails bool
}

func (f fakeCluster) client(t *testing.T) *fake.Clientset {
	cs := fake.NewClientset()
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		if p.Name == "server" {
			if f.serverFails {
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "no such image"}}}}
				p.Status.Phase = corev1.PodFailed
				return false, nil, nil
			}
			p.Status.Phase = corev1.PodRunning
			p.Status.PodIP = "10.244.0.7"
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			return false, nil, nil
		}
		if !slices.Contains(p.Spec.Containers[0].Args, "10.244.0.7:8080") {
			t.Errorf("client pod %s does not dial the server: %v", p.Name, p.Spec.Containers[0].Args)
		}
		pols, err := cs.Tracker().List(
			networkPolicyGVR, networkPolicyGVK, p.Namespace)
		if err != nil {
			t.Fatal(err)
		}
		hasPolicy := len(pols.(*networkingv1.NetworkPolicyList).Items) > 0
		blocked := hasPolicy && f.enforces
		reachable := !f.podNetBroke && !blocked
		expectBlocked := slices.Contains(p.Spec.Containers[0].Args, "blocked")
		ok := reachable != expectBlocked
		p.Status.Phase = corev1.PodSucceeded
		code := int32(0)
		if !ok {
			p.Status.Phase, code = corev1.PodFailed, ProbeUnexpected
		}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: code}}}}
		return false, nil, nil
	})
	return cs
}

func runNetpol(t *testing.T, f fakeCluster) (Result, *fake.Clientset) {
	t.Helper()
	cs := f.client(t)
	c := &NetworkPolicy{Client: cs, Image: "ployd.local/ployd-preflight:e2e", Poll: time.Millisecond,
		ProbeTimeout: time.Second, Suffix: "t1", Labels: map[string]string{"app.kubernetes.io/instance": "ployd"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Run(ctx), cs
}

func TestNetworkPolicyPassesWhenEnforced(t *testing.T) {
	res, cs := runNetpol(t, fakeCluster{enforces: true})
	if res.Status != Pass {
		t.Fatalf("status %s: %s %v", res.Status, res.Message, res.Details)
	}
	// The deny policy selected the server, and the namespace is gone.
	if _, err := cs.CoreV1().Namespaces().Get(context.Background(), "ployd-preflight-t1", metav1.GetOptions{}); err == nil {
		t.Error("probe namespace was not deleted")
	}
	var created []string
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" {
			created = append(created, a.GetResource().Resource+"/"+a.(k8stesting.CreateAction).GetObject().(metav1.Object).GetName())
		}
	}
	want := []string{"namespaces/ployd-preflight-t1", "pods/server", "pods/client-open", "networkpolicies/deny-server-ingress", "pods/client-denied"}
	if !slices.Equal(created, want) {
		t.Errorf("created %v, want %v", created, want)
	}
}

func TestNetworkPolicyFailsWhenCNIIgnoresPolicy(t *testing.T) {
	res, cs := runNetpol(t, fakeCluster{enforces: false})
	if res.Status != Fail || !strings.Contains(res.Message, "does not enforce NetworkPolicy") {
		t.Fatalf("got %s: %s", res.Status, res.Message)
	}
	if _, err := cs.CoreV1().Namespaces().Get(context.Background(), "ployd-preflight-t1", metav1.GetOptions{}); err == nil {
		t.Error("probe namespace was not deleted after a failure")
	}
}

func TestNetworkPolicyFailsWithoutBaseline(t *testing.T) {
	res, _ := runNetpol(t, fakeCluster{enforces: true, podNetBroke: true})
	if res.Status != Fail || !strings.Contains(res.Message, "cannot be tested") {
		t.Fatalf("got %s: %s", res.Status, res.Message)
	}
}

func TestNetworkPolicyServerPodFails(t *testing.T) {
	res, _ := runNetpol(t, fakeCluster{serverFails: true})
	if res.Status != Fail || !strings.Contains(res.Message, "did not start") {
		t.Fatalf("got %s: %s", res.Status, res.Message)
	}
}

func TestNetworkPolicyPodsAreRestricted(t *testing.T) {
	c := &NetworkPolicy{Image: "img"}
	p := c.pod("server", nil, []string{"serve"})
	sc := p.Spec.Containers[0].SecurityContext
	if !*p.Spec.SecurityContext.RunAsNonRoot || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem ||
		len(sc.Capabilities.Drop) != 1 || *p.Spec.AutomountServiceAccountToken {
		t.Errorf("probe pod is not locked down: %+v %+v", p.Spec.SecurityContext, sc)
	}
}

func TestProbeAgainstRealSockets(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Find a free port, then serve on it.
	addr := freeAddr(t)
	go func() { _ = Serve(ctx, addr) }()
	pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
	defer pcancel()
	if err := Probe(pctx, ProbeOptions{Addr: addr, Interval: 20 * time.Millisecond}); err != nil {
		t.Fatalf("open probe: %v", err)
	}
	// Expecting blocked against a live server times out with an error.
	bctx, bcancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer bcancel()
	if err := Probe(bctx, ProbeOptions{Addr: addr, ExpectBlocked: true, Interval: 20 * time.Millisecond}); err == nil {
		t.Fatal("blocked probe passed against an open server")
	}
	// Nothing listening: blocked succeeds after three refusals.
	closed := freeAddr(t)
	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	defer ccancel()
	if err := Probe(cctx, ProbeOptions{Addr: closed, ExpectBlocked: true, Interval: 10 * time.Millisecond}); err != nil {
		t.Fatalf("blocked probe on a closed port: %v", err)
	}
}
