// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package bundle_test

import (
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/bundle"
)

const ns = "ployd-t-acme"

func pod(spec string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\nspec:\n  template:\n    spec:\n" + spec
}

func TestDecode(t *testing.T) {
	objs, err := bundle.Decode([]byte("---\n---\n{}\n---\napiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: ConfigMap\n  metadata: {name: a, uid: x, creationTimestamp: null}\n  status: {}\n---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: b}\nport: {k: 1}\n"))
	if err != nil || len(objs) != 2 {
		t.Fatalf("%v %v", objs, err)
	}
	if objs[0].GetName() != "a" || objs[0].GetUID() != "" || objs[0].Object["status"] != nil {
		t.Fatalf("not cleaned: %v", objs[0].Object)
	}
	if n, _, _ := nestedInt(objs[1].Object, "port", "k"); n != 1 {
		t.Fatalf("integer decoded as %T", objs[1].Object["data"])
	}
	b, err := bundle.Encode(objs)
	if err != nil {
		t.Fatal(err)
	}
	back, err := bundle.Decode(b)
	if err != nil || len(back) != 2 || !strings.HasPrefix(bundle.Key(bundle.Digest(b)), "bundles/") {
		t.Fatalf("round trip %v %v", back, err)
	}
}

func nestedInt(m map[string]any, path ...string) (int64, bool, error) {
	for _, p := range path[:len(path)-1] {
		m, _ = m[p].(map[string]any)
	}
	n, ok := m[path[len(path)-1]].(int64)
	return n, ok, nil
}

func TestValidate(t *testing.T) {
	for name, c := range map[string]struct{ doc, want string }{
		"ok":                       {pod("      containers: [{name: a, securityContext: {capabilities: {add: [NET_BIND_SERVICE]}}}]\n"), ""},
		"namespace escape":         {"apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a, namespace: kube-system}\n", `namespace "kube-system" is not the team namespace`},
		"own namespace":            {"apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a, namespace: " + ns + "}\n", ""},
		"cluster-scoped kind":      {"apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata: {name: a}\n", "ClusterRole.rbac.authorization.k8s.io is not allowed"},
		"namespace kind":           {"apiVersion: v1\nkind: Namespace\nmetadata: {name: a}\n", "Namespace is not allowed"},
		"secret":                   {"apiVersion: v1\nkind: Secret\nmetadata: {name: a}\n", "Secret is not allowed"},
		"role":                     {"apiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata: {name: a}\n", "not allowed"},
		"network policy":           {"apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata: {name: a}\n", "not allowed"},
		"ingress":                  {"apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata: {name: a}\n", "not allowed"},
		"group of an allowed kind": {"apiVersion: evil.io/v1\nkind: Deployment\nmetadata: {name: a}\n", "not allowed"},
		"privileged":               {pod("      containers: [{name: a, securityContext: {privileged: true}}]\n"), "container a is privileged"},
		"escalation":               {pod("      containers: [{name: a, securityContext: {allowPrivilegeEscalation: true}}]\n"), "privilege escalation"},
		"capability":               {pod("      initContainers: [{name: i, securityContext: {capabilities: {add: [SYS_ADMIN]}}}]\n"), "adds capability SYS_ADMIN"},
		"hostPath":                 {pod("      volumes: [{name: v, hostPath: {path: /}}]\n"), "hostPath"},
		"hostNetwork":              {pod("      hostNetwork: true\n"), "hostNetwork"},
		"hostPID":                  {pod("      hostPID: true\n"), "hostPID"},
		"hostPort":                 {pod("      containers: [{name: a, ports: [{containerPort: 80, hostPort: 80}]}]\n"), "hostPort"},
		"cronjob pod":              {"apiVersion: batch/v1\nkind: CronJob\nmetadata: {name: a}\nspec:\n  jobTemplate:\n    spec:\n      template:\n        spec:\n          hostPID: true\n", "hostPID"},
		"nodeport":                 {"apiVersion: v1\nkind: Service\nmetadata: {name: a}\nspec: {type: NodePort}\n", "NodePort"},
		"hook":                     {"apiVersion: batch/v1\nkind: Job\nmetadata: {name: a, annotations: {helm.sh/hook: pre-install}}\n", "hook"},
		"no name":                  {"apiVersion: v1\nkind: ConfigMap\nmetadata: {generateName: a-}\n", "no name"},
		"duplicate":                {"apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n", "appears twice"},
	} {
		t.Run(name, func(t *testing.T) {
			objs, err := bundle.Decode([]byte(c.doc))
			if err != nil {
				t.Fatal(err)
			}
			err = bundle.Validate(objs, ns)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}
