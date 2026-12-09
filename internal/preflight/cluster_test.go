// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestKubeVersion(t *testing.T) {
	for _, tc := range []struct {
		major, minor, git string
		want              Status
	}{
		{"1", "34", "v1.34.1", Pass},
		{"1", "31+", "v1.31.4-gke.100", Pass},
		{"1", "30", "v1.30.9", Fail},
		{"2", "0", "v2.0.0", Pass},
		{"1", "x", "v1.x", Fail},
	} {
		cs := fake.NewClientset()
		cs.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{Major: tc.major, Minor: tc.minor, GitVersion: tc.git}
		res := (&KubeVersion{Client: cs, Min: "1.31"}).Run(context.Background())
		if res.Status != tc.want {
			t.Errorf("%s: got %s %q, want %s", tc.git, res.Status, res.Message, tc.want)
		}
	}
}

func sc(name string, isDefault bool) *storagev1.StorageClass {
	s := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "rancher.io/local-path"}
	if isDefault {
		s.Annotations = map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}
	}
	return s
}

func TestStorageClass(t *testing.T) {
	for _, tc := range []struct {
		name    string
		objs    []runtime.Object
		named   string
		want    Status
		message string
	}{
		{"one default", []runtime.Object{sc("standard", true), sc("nvme", false)}, "", Pass, "standard"},
		{"none", []runtime.Object{sc("nvme", false)}, "", Fail, "no default StorageClass"},
		{"empty cluster", nil, "", Fail, "no default StorageClass"},
		{"two defaults", []runtime.Object{sc("a", true), sc("b", true)}, "", Warn, "more than one"},
		{"named cache class exists", []runtime.Object{sc("standard", true), sc("nvme", false)}, "nvme", Pass, "standard"},
		{"named cache class missing", []runtime.Object{sc("standard", true)}, "nvme", Fail, `"nvme" does not exist`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := (&StorageClass{Client: fake.NewClientset(tc.objs...), Named: tc.named}).Run(context.Background())
			if res.Status != tc.want || !strings.Contains(res.Message, tc.message) {
				t.Fatalf("got %s %q", res.Status, res.Message)
			}
		})
	}
	beta := sc("old", false)
	beta.Annotations = map[string]string{"storageclass.beta.kubernetes.io/is-default-class": "true"}
	if res := (&StorageClass{Client: fake.NewClientset(beta)}).Run(context.Background()); res.Status != Pass {
		t.Errorf("beta annotation: %v", res)
	}
}

func node(name string, tainted, nvme bool) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
	if tainted {
		n.Spec.Taints = []corev1.Taint{{Key: "ployd.dev/builder", Value: "true", Effect: corev1.TaintEffectNoSchedule}}
	}
	if nvme {
		n.Labels["ployd.dev/local-nvme"] = "true"
	}
	return n
}

func TestBuilderPool(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nodes   []runtime.Object
		want    Status
		message string
	}{
		{"no builder nodes", []runtime.Object{node("a", false, false)}, Warn, "no node is tainted"},
		{"builders without nvme", []runtime.Object{node("a", false, false), node("b", true, false)}, Warn, "none labelled"},
		{"some nvme", []runtime.Object{node("b", true, true), node("c", true, false)}, Warn, "1 of 2"},
		{"all nvme", []runtime.Object{node("a", false, true), node("b", true, true)}, Pass, "1 builder nodes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := (&BuilderPool{Client: fake.NewClientset(tc.nodes...), TaintKey: "ployd.dev/builder", NVMeLabel: "ployd.dev/local-nvme"}).Run(context.Background())
			if res.Status != tc.want || !strings.Contains(res.Message, tc.message) {
				t.Fatalf("got %s %q", res.Status, res.Message)
			}
		})
	}
	// A PreferNoSchedule taint does not reserve a node.
	soft := node("s", false, true)
	soft.Spec.Taints = []corev1.Taint{{Key: "ployd.dev/builder", Effect: corev1.TaintEffectPreferNoSchedule}}
	if res := (&BuilderPool{Client: fake.NewClientset(soft), TaintKey: "ployd.dev/builder", NVMeLabel: "ployd.dev/local-nvme"}).Run(context.Background()); res.Status != Warn {
		t.Errorf("soft taint counted: %v", res)
	}
}
