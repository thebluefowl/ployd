// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// External env vars (WP-28): a variable that references a store of External
// Secrets Operator (ESO) is not in Postgres. The operator renders an
// ExternalSecret <environment CR>-ext in the team namespace; ESO fills the
// Secret of the same name, which the pods read after the per-Environment
// Secret. The pod template carries a hash of that Secret's data, so a
// rotated value rolls the pods and an unchanged one does not.
const (
	// ExternalSuffix names the ExternalSecret and its Secret.
	ExternalSuffix = "-ext"
	// externalRefresh is how often ESO reads the remote store, and
	// externalRecheck how often the operator looks at the Secret ESO wrote.
	externalRefresh = "1m"
	externalRecheck = 30 * time.Second
	// externalWait is how long to wait before looking again at a Secret that
	// is not ready, or at an ESO that is not installed.
	externalWait = 15 * time.Second
)

// ExternalSecretGVK is ESO's ExternalSecret. v1 is served from ESO 0.17;
// the chart's hack/install-prereqs.sh and e2e pin a release that has it.
var ExternalSecretGVK = schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "ExternalSecret"}

// externalPending says the environment cannot render yet because its
// external variables are not usable; the release already serving keeps
// serving.
type externalPending struct{ Reason, Message string }

func (e *externalPending) Error() string { return e.Reason + ": " + e.Message }

// renderExternalSecret is the ExternalSecret that makes each variable of
// refs a key of the Secret name; stores maps an allowed store name to its
// kind.
func renderExternalSecret(env *v1alpha1.Environment, name string, lbl map[string]string,
	refs map[string]db.EnvVar, stores map[string]string) *unstructured.Unstructured {
	keys := make([]string, 0, len(refs))
	for k := range refs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var store string
	data := make([]any, 0, len(keys))
	for _, k := range keys {
		v := refs[k]
		store = *v.ExtStore
		remote := map[string]any{"key": *v.ExtKey}
		if v.ExtProperty != nil && *v.ExtProperty != "" {
			remote["property"] = *v.ExtProperty
		}
		data = append(data, map[string]any{"secretKey": k, "remoteRef": remote})
	}
	tl := map[string]any{}
	for k, v := range lbl {
		tl[k] = v
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"refreshInterval": externalRefresh,
		"secretStoreRef":  map[string]any{"name": store, "kind": stores[store]},
		"target": map[string]any{"name": name, "creationPolicy": "Owner",
			"template": map[string]any{"metadata": map[string]any{"labels": tl}}},
		"data": data,
	}}}
	u.SetGroupVersionKind(ExternalSecretGVK)
	u.SetNamespace(env.Namespace)
	u.SetName(name)
	u.SetLabels(lbl)
	return u
}

// externalEnv makes the environment's ExternalSecret and returns the name
// and content hash of the Secret ESO wrote ("" without external variables),
// or an *externalPending.
func (r *EnvironmentReconciler) externalEnv(ctx context.Context, env *v1alpha1.Environment, prj ProjectRow,
	row EnvironmentRow) (string, string, error) {
	name := env.Name + ExternalSuffix
	refs, err := r.Store.ExternalEnv(ctx, prj, row)
	if err != nil {
		return "", "", err
	}
	es := workload.Unstructured(ExternalSecretGVK, env.Namespace, name)
	if len(refs) == 0 {
		// The Secret goes with it (creationPolicy Owner).
		if err := r.Client.Delete(ctx, es); client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
			return "", "", err
		}
		return "", "", nil
	}
	stores, err := r.allowedStores(ctx)
	if err != nil {
		return "", "", err
	}
	for k, v := range refs {
		if _, ok := stores[*v.ExtStore]; !ok {
			return "", "", &externalPending{"ExternalSecretStoreNotAllowed", fmt.Sprintf(
				"%s references the store %s, which PloydConfig spec.externalSecrets.allowedStores does not list", k, *v.ExtStore)}
		}
	}
	if n := distinctStores(refs); n > 1 {
		return "", "", &externalPending{"ExternalSecretStoreNotAllowed",
			"one environment may use one external store; its variables name " + fmt.Sprint(n)}
	}
	es = renderExternalSecret(env, name, labels(prj.TeamID, prj.ID, row.ID, ""), refs, stores)
	if err := r.applyOwned(ctx, env, es); err != nil {
		if meta.IsNoMatchError(err) {
			return "", "", &externalPending{"ExternalSecretsUnavailable",
				"External Secrets Operator is not installed (no " + ExternalSecretGVK.GroupKind().String() + " CRD), so external variables cannot be delivered"}
		}
		return "", "", err
	}
	var sec corev1.Secret
	err = r.Reader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &sec)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", "", err
	}
	values := map[string]string{}
	for k := range refs {
		v, ok := sec.Data[k]
		if !ok {
			return "", "", &externalPending{"ExternalSecretPending", "waiting for External Secrets Operator to sync " + k +
				r.externalStatus(ctx, env.Namespace, name)}
		}
		values[k] = string(v)
	}
	return name, envHash(values), nil
}

func distinctStores(refs map[string]db.EnvVar) int {
	seen := map[string]bool{}
	for _, v := range refs {
		seen[*v.ExtStore] = true
	}
	return len(seen)
}

// externalStatus is ESO's own reason the Secret is not there, " (...)".
func (r *EnvironmentReconciler) externalStatus(ctx context.Context, ns, name string) string {
	u := workload.Unstructured(ExternalSecretGVK, ns, name)
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
		return ""
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == "Ready" && m["status"] != "True" {
			return fmt.Sprintf(" (%v: %v)", m["reason"], m["message"])
		}
	}
	return ""
}

// allowedStores maps each store PloydConfig allows to its kind.
func (r *EnvironmentReconciler) allowedStores(ctx context.Context) (map[string]string, error) {
	var cfg v1alpha1.PloydConfig
	if err := r.Client.Get(ctx, types.NamespacedName{Name: PloydConfigName}, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	out := map[string]string{}
	if es := cfg.Spec.ExternalSecrets; es != nil {
		for _, s := range es.AllowedStores {
			out[s.Name] = s.Kind
			if s.Kind == "" {
				out[s.Name] = "ClusterSecretStore"
			}
		}
	}
	return out, nil
}
