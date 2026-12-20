// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package chart

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The operator's ClusterRole grants every resource its controllers watch
// or write. A watch the role does not allow fails only on a cluster
// (wave 7: the Domain controller's informer was refused at cluster scope,
// so no custom domain was ever projected), so this lists them here:
// every Ployd CRD the chart installs, derived from charts/ployd/crds, and
// the Kubernetes, Gateway API and cert-manager resources the operator
// touches (internal/operator: controllers.go For/Owns/Watches, teamns.go,
// domain.go, gateway.go, environment.go, predeploy.go).
func TestOperatorClusterRoleCoversWhatItWatches(t *testing.T) {
	verbs := operatorVerbs(t, mustRender(t))
	all := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	want := map[string][]string{}

	crds, err := filepath.Glob(filepath.Join(chartDir(), "crds", "*.yaml"))
	if err != nil || len(crds) == 0 {
		t.Fatalf("no CRDs: %v", err)
	}
	for _, f := range crds {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var crd object
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		group, _ := get(crd, "spec.group").(string)
		plural, _ := get(crd, "spec.names.plural").(string)
		if group == "" || plural == "" {
			t.Fatalf("%s: no group or plural", f)
		}
		want[group+"/"+plural] = all
		for _, v := range get(crd, "spec.versions").([]any) {
			if get(v, "subresources.status") != nil {
				want[group+"/"+plural+"/status"] = []string{"get", "update", "patch"}
			}
		}
	}
	for res, vs := range map[string][]string{
		// Owner references with blockOwnerDeletion.
		"ployd.dev/projects/finalizers":     {"update"},
		"ployd.dev/environments/finalizers": {"update"},
		"ployd.dev/ploydconfigs/finalizers": {"update"},
		"ployd.dev/domains/finalizers":      {"update"},
		"ployd.dev/jobs/finalizers":         {"update"},
		// The operator applies its CRDs at start (WP-33).
		"apiextensions.k8s.io/customresourcedefinitions": {"get", "create", "patch"},
		// Team namespaces (WP-18).
		"/namespaces":     {"get", "list", "watch", "create", "patch", "delete"},
		"/resourcequotas": {"get", "list", "watch", "create", "patch", "delete"},
		"/limitranges":    {"get", "list", "watch", "create", "patch", "delete"},
		// Server apps (WP-13) and pre-deploy Jobs (WP-30).
		"apps/deployments":                       all,
		"apps/statefulsets":                      all, // SQLite apps (WP-21)
		"/serviceaccounts":                       all,
		"rbac.authorization.k8s.io/rolebindings": all,
		"coordination.k8s.io/leases":             {"get"},
		"/services":                              all,
		"/secrets":                               all,
		"/pods":                                  {"get", "list"},
		"/pods/log":                              {"get"},
		"/events":                                {"create", "patch"},
		"batch/jobs":                             all, // and command jobs (WP-19b), watched
		"batch/cronjobs":                         all,
		"autoscaling/horizontalpodautoscalers":   all,
		"networking.k8s.io/networkpolicies":      all,
		// The Gateway, routes, edge and wake ReferenceGrants (WP-08,
		// WP-16), custom domains' ListenerSets and Certificates (WP-17).
		"gateway.networking.k8s.io/gateways":        all,
		"gateway.networking.k8s.io/httproutes":      all,
		"gateway.networking.k8s.io/referencegrants": all,
		"gateway.networking.k8s.io/listenersets":    all,
		"cert-manager.io/certificates":              all,
		// Env vars backed by External Secrets Operator (WP-28).
		"external-secrets.io/externalsecrets": all,
	} {
		want[res] = vs
	}
	for res, vs := range want {
		for _, v := range vs {
			if !slices.Contains(verbs[res], v) && !slices.Contains(verbs[res], "*") {
				t.Errorf("the operator's ClusterRole does not allow %s on %s (has %v)", v, res, verbs[res])
			}
		}
	}
}

// operatorVerbs maps "group/resource" to the verbs the operator's
// ClusterRole allows.
func operatorVerbs(t *testing.T, objs []object) map[string][]string {
	t.Helper()
	var role object
	for _, o := range objs {
		if name, _ := get(o, "metadata.name").(string); o["kind"] == "ClusterRole" && strings.HasSuffix(name, "-operator") {
			role = o
		}
	}
	if role == nil {
		t.Fatal("no operator ClusterRole")
	}
	verbs := map[string][]string{}
	for _, r := range get(role, "rules").([]any) {
		rule := r.(map[string]any)
		groups, _ := rule["apiGroups"].([]any)
		resources, _ := rule["resources"].([]any)
		vs, _ := rule["verbs"].([]any)
		for _, g := range groups {
			for _, res := range resources {
				key := g.(string) + "/" + res.(string)
				for _, v := range vs {
					verbs[key] = append(verbs[key], v.(string))
				}
			}
		}
	}
	return verbs
}
