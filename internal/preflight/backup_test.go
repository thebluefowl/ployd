// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func pluginService(labelled bool) *corev1.Service {
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "barman-cloud", Namespace: "cnpg-system"}}
	if labelled {
		s.Labels = map[string]string{pluginNameLabel: BarmanPluginName}
	}
	return s
}

// w6bak: backups are on in the install profiles, so the preflight refuses
// a cnpg install without the barman-cloud plugin and warns when backups
// are on for a database they cannot cover.
func TestBackupPlugin(t *testing.T) {
	both := []runtime.Object{crd(cnpgClusterCRD, "", "v1"), crd(barmanObjectStoreCRD, "", "v1")}
	for _, tc := range []struct {
		name    string
		enabled bool
		mode    string
		crds    []runtime.Object
		svc     []runtime.Object
		want    Status
		msg     string
	}{
		{"off", false, "cnpg", nil, nil, Skip, "backup.enabled is off"},
		{"external", true, "external", nil, nil, Skip, "own tooling"},
		{"dev", true, "dev", nil, nil, Warn, "nothing is backed up"},
		{"no cnpg", true, "cnpg", nil, nil, Fail, "CloudNativePG is not installed"},
		{"no plugin CRD", true, "cnpg", both[:1], nil, Fail, "barman-cloud plugin is not installed"},
		{"CRD but no plugin", true, "cnpg", both, []runtime.Object{pluginService(false)}, Fail, "plugin is not running"},
		{"ready", true, "cnpg", both, []runtime.Object{pluginService(true)}, Pass, "cnpg-system/barman-cloud"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{crdGVR: "CustomResourceDefinitionList"}, tc.crds...)
			c := &BackupPlugin{Enabled: tc.enabled, Mode: tc.mode, CRDs: dc, Kube: fake.NewClientset(tc.svc...)}
			res := c.Run(context.Background())
			if res.Status != tc.want || !strings.Contains(res.Message, tc.msg) {
				t.Fatalf("got %s %q %v", res.Status, res.Message, res.Details)
			}
			if res.Status == Fail && tc.name != "no cnpg" && !strings.Contains(strings.Join(res.Details, " "), "backup.enabled=false") {
				t.Errorf("a failure must say how to turn backups off: %v", res.Details)
			}
		})
	}
}
