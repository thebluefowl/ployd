// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

// WP-28: env vars backed by External Secrets Operator. envtest has no ESO,
// so the test installs a stand-in ExternalSecret CRD (testdata) and plays
// ESO's part: it writes the Secret the ExternalSecret names.
package operator_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

func allowStores(t *testing.T, stores ...v1alpha1.ExternalSecretStore) {
	t.Helper()
	ctx := context.Background()
	var pc v1alpha1.PloydConfig
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "ployd"}, &pc); err != nil {
		t.Fatal(err)
	}
	pc.Spec.ExternalSecrets = &v1alpha1.ExternalSecretsSpec{AllowedStores: stores}
	if err := k8sClient.Update(ctx, &pc); err != nil {
		t.Fatal(err)
	}
}

func envReason(s seeded) func() (string, error) {
	return func() (string, error) {
		env, err := getEnv(s)
		if err != nil {
			return "", err
		}
		if c := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionReady); c != nil {
			return c.Reason, nil
		}
		return "", nil
	}
}

func awaitReason(t *testing.T, s seeded, want string) {
	t.Helper()
	eventually(t, "reason "+want, func() error {
		got, err := envReason(s)()
		if err == nil && got != want {
			err = fmt.Errorf("reason %q", got)
		}
		return err
	})
}

// A Vault-backed variable reaches the pods through an ExternalSecret and the
// Secret ESO writes; a rotated value changes the pod template (the pods
// roll), an unchanged one does not. Without ESO, or with a store the admin
// has not allowed, nothing renders and the environment says why.
func TestExternalEnvRotation(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "ext-env")
	name := operator.CRName(s.env.ID)
	ext := name + operator.ExternalSuffix
	prop := "password"
	for _, v := range []db.EnvVar{
		{Key: "PLAIN", Kind: "runtime", Scope: "production", Value: "x"},
		{Key: "DB_PASSWORD", Kind: "runtime", Scope: "production", Source: db.SourceExternal,
			ExtStore: new("vault"), ExtKey: new("kv/db"), ExtProperty: &prop},
	} {
		v.ProjectID = s.prj.ID
		if _, err := store.EnvVars.Create(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	allowStores(t, v1alpha1.ExternalSecretStore{Name: "vault", Kind: "ClusterSecretStore"})
	t.Cleanup(func() { allowStores(t) })
	seedServerRelease(t, s, s.env.ID, image(40), nil)

	// ESO is not installed.
	awaitReason(t, s, "ExternalSecretsUnavailable")
	if _, err := getDeployment(s.ns(), name); err == nil {
		t.Fatal("rendered without ESO")
	}

	raw, err := os.ReadFile(filepath.Join(testdataDir(), "external-secrets", "externalsecrets.external-secrets.io.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(raw, &crd.Object); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(ctx, crd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, crd) })
	enqueue := func() {
		if _, err := store.Outbox.Enqueue(ctx, "environment", s.env.ID); err != nil {
			t.Fatal(err)
		}
	}

	// ESO has not written the Secret yet: the pods wait for it.
	eventually(t, "ExternalSecret", func() error {
		enqueue()
		es, err := getU(operator.ExternalSecretGVK, s.ns(), ext)
		if err != nil {
			return err
		}
		data, _, _ := unstructured.NestedSlice(es.Object, "spec", "data")
		ref, _, _ := unstructured.NestedString(es.Object, "spec", "secretStoreRef", "kind")
		target, _, _ := unstructured.NestedString(es.Object, "spec", "target", "name")
		first, _ := data[0].(map[string]any)
		rr, _ := first["remoteRef"].(map[string]any)
		if len(data) != 1 || first["secretKey"] != "DB_PASSWORD" || rr["key"] != "kv/db" || rr["property"] != "password" ||
			ref != "ClusterSecretStore" || target != ext || es.GetLabels()[v1alpha1.LabelEnvironment] != s.env.ID ||
			len(es.GetOwnerReferences()) != 1 {
			return fmt.Errorf("ExternalSecret %v", es.Object["spec"])
		}
		return nil
	})
	awaitReason(t, s, "ExternalSecretPending")
	if _, err := getDeployment(s.ns(), name); err == nil {
		t.Fatal("rendered before ESO wrote the Secret")
	}

	// ESO writes the Secret.
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.ns(), Name: ext},
		Data: map[string][]byte{"DB_PASSWORD": []byte("v1")}}
	if err := k8sClient.Create(ctx, sec); err != nil {
		t.Fatal(err)
	}
	var first string
	eventually(t, "Deployment reads the external Secret", func() error {
		d, err := getDeployment(s.ns(), name)
		if err != nil {
			return err
		}
		c := d.Spec.Template.Spec.Containers[0]
		first = d.Spec.Template.Annotations[workload.AnnotationExternalEnvHash]
		if len(c.EnvFrom) != 2 || c.EnvFrom[0].SecretRef.Name != name+operator.EnvSecretSuffix || c.EnvFrom[1].SecretRef.Name != ext || first == "" {
			return fmt.Errorf("envFrom %v, hash %q", c.EnvFrom, first)
		}
		return nil
	})
	var plain corev1.Secret
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name + operator.EnvSecretSuffix}, &plain); err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.Data["DB_PASSWORD"]; ok || string(plain.Data["PLAIN"]) != "x" {
		t.Fatalf("an external value is not stored in the env Secret: %v", plain.Data)
	}

	// Nothing rotated: the template stays.
	d0, _ := getDeployment(s.ns(), name)
	for range 3 {
		enqueue()
		time.Sleep(500 * time.Millisecond)
	}
	if d, _ := getDeployment(s.ns(), name); d.Generation != d0.Generation {
		t.Fatalf("pods rolled without a rotation: generation %d -> %d", d0.Generation, d.Generation)
	}

	// Rotation.
	sec.Data["DB_PASSWORD"] = []byte("v2")
	if err := k8sClient.Update(ctx, sec); err != nil {
		t.Fatal(err)
	}
	eventually(t, "rotation rolls the pods", func() error {
		enqueue()
		d, err := getDeployment(s.ns(), name)
		if err != nil {
			return err
		}
		if h := d.Spec.Template.Annotations[workload.AnnotationExternalEnvHash]; h == first || h == "" {
			return fmt.Errorf("hash %q", h)
		}
		return nil
	})

	// The admin removes the store: the variable is refused, not rendered.
	allowStores(t)
	awaitReason(t, s, "ExternalSecretStoreNotAllowed")
}

func testdataDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "testdata")
}
