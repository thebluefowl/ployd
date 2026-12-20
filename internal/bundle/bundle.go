// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package bundle is the manifest bundle of the manifests and helm workload
// types (WP-29): the build renders a repo's YAML, Kustomize or Helm chart
// into one multi-document YAML stored by content, and the operator applies
// it to the team namespace. Both sides run Validate, the guardrails: team
// namespace only, a kind allowlist and no pod that reaches past its own
// sandbox. The operator is the trust boundary; the build checks too, so a
// bad repo fails the build with a message instead of a stuck deploy.
package bundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// Limits on a bundle.
const (
	MaxBytes   = 8 << 20
	MaxObjects = 500
)

// AllowedKinds are the kinds a bundle may hold, by "group/Kind" (core is
// "/Kind"). Secrets are not here (runtime env vars are the secret path: the
// operator adds the environment's Secret to every container), nor RBAC
// kinds, nor NetworkPolicy (Ployd owns network policy), nor Ingress or
// HTTPRoute (Ployd owns routing).
var AllowedKinds = []string{
	"apps/Deployment", "apps/StatefulSet", "/Service", "/ConfigMap", "/ServiceAccount",
	"autoscaling/HorizontalPodAutoscaler", "policy/PodDisruptionBudget", "batch/Job", "batch/CronJob",
}

// HookAnnotation marks a Helm hook; hooks are never run.
const HookAnnotation = "helm.sh/hook"

// Decode parses multi-document YAML (or JSON), flattening Lists and
// skipping empty documents, and drops fields the API server owns.
func Decode(data []byte) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		// RawExtension keeps the document's JSON, which unstructured decodes
		// with integers as int64.
		var raw runtime.RawExtension
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("bundle: %w", err)
		}
		if len(raw.Raw) == 0 || string(bytes.TrimSpace(raw.Raw)) == "{}" {
			continue
		}
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(raw.Raw); err != nil {
			return nil, fmt.Errorf("bundle: %w", err)
		}
		if u.IsList() {
			if err := u.EachListItem(func(o runtime.Object) error {
				out = append(out, clean(o.(*unstructured.Unstructured)))
				return nil
			}); err != nil {
				return nil, fmt.Errorf("bundle: %w", err)
			}
			continue
		}
		out = append(out, clean(u))
	}
}

func clean(u *unstructured.Unstructured) *unstructured.Unstructured {
	delete(u.Object, "status")
	for _, f := range []string{"creationTimestamp", "resourceVersion", "uid", "managedFields", "ownerReferences", "generation", "selfLink"} {
		unstructured.RemoveNestedField(u.Object, "metadata", f)
	}
	return u
}

// Encode is the bundle's stored form: documents separated by "---", in the
// order given (renderers are deterministic).
func Encode(objs []*unstructured.Unstructured) ([]byte, error) {
	var b bytes.Buffer
	for _, o := range objs {
		y, err := sigsyaml.Marshal(o.Object)
		if err != nil {
			return nil, err
		}
		b.WriteString("---\n")
		b.Write(y)
	}
	if b.Len() > MaxBytes {
		return nil, fmt.Errorf("bundle: %d bytes is over the %d byte limit", b.Len(), MaxBytes)
	}
	return b.Bytes(), nil
}

// Digest is "sha256:<hex>" of the stored bundle.
func Digest(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// Key is where a bundle with digest d is stored.
func Key(d string) string { return "bundles/" + strings.TrimPrefix(d, "sha256:") + ".yaml" }

// Validate checks a bundle against the guardrails and returns every
// problem. namespace is the team namespace: an object may name it or none.
func Validate(objs []*unstructured.Unstructured, namespace string) error {
	var errs []error
	if len(objs) > MaxObjects {
		errs = append(errs, fmt.Errorf("%d objects is over the limit of %d", len(objs), MaxObjects))
	}
	seen := map[string]bool{}
	for _, o := range objs {
		gk := o.GroupVersionKind().GroupKind()
		id := fmt.Sprintf("%s %q", gk.Kind, o.GetName())
		switch {
		case gk.Kind == "" || o.GetAPIVersion() == "":
			errs = append(errs, fmt.Errorf("an object has no apiVersion or kind"))
			continue
		case o.GetName() == "":
			errs = append(errs, fmt.Errorf("%s has no name (generateName is not supported)", gk.Kind))
			continue
		case !slices.Contains(AllowedKinds, gk.Group+"/"+gk.Kind):
			errs = append(errs, fmt.Errorf("%s: kind %s is not allowed (allowed: %s)", id, gk, strings.Join(AllowedKinds, ", ")))
			continue
		case o.GetNamespace() != "" && o.GetNamespace() != namespace:
			errs = append(errs, fmt.Errorf("%s: namespace %q is not the team namespace %q", id, o.GetNamespace(), namespace))
		case seen[gk.String()+"/"+o.GetName()]:
			errs = append(errs, fmt.Errorf("%s appears twice", id))
		}
		seen[gk.String()+"/"+o.GetName()] = true
		if _, hook := o.GetAnnotations()[HookAnnotation]; hook {
			errs = append(errs, fmt.Errorf("%s is a Helm hook; hooks are not run", id))
		}
		if gk.Kind == "Service" {
			if t, _, _ := unstructured.NestedString(o.Object, "spec", "type"); t != "" && t != "ClusterIP" {
				errs = append(errs, fmt.Errorf("%s: type %s is not allowed (traffic enters through the Gateway)", id, t))
			}
		}
		if spec := PodSpec(o); spec != nil {
			for _, p := range podProblems(spec) {
				errs = append(errs, fmt.Errorf("%s: %s", id, p))
			}
		}
	}
	return errors.Join(errs...)
}

// PodSpec returns the pod spec of a workload object, nil for other kinds.
func PodSpec(o *unstructured.Unstructured) map[string]any {
	path := []string{"spec", "template", "spec"}
	switch o.GetKind() {
	case "Deployment", "StatefulSet", "Job":
	case "CronJob":
		path = []string{"spec", "jobTemplate", "spec", "template", "spec"}
	default:
		return nil
	}
	m, _, _ := unstructured.NestedMap(o.Object, path...)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// podProblems lists what a pod spec does that the restricted PodSecurity
// profile of the team namespace would refuse anyway: validated here so the
// failure is a message at build time, not a pod that never starts.
func podProblems(spec map[string]any) []string {
	var out []string
	for _, f := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if v, _ := spec[f].(bool); v {
			out = append(out, f+" is not allowed")
		}
	}
	if vols, _ := spec["volumes"].([]any); vols != nil {
		for _, v := range vols {
			if m, _ := v.(map[string]any); m != nil && (m["hostPath"] != nil) {
				out = append(out, "hostPath volumes are not allowed")
			}
		}
	}
	for _, key := range []string{"containers", "initContainers", "ephemeralContainers"} {
		cs, _ := spec[key].([]any)
		for _, c := range cs {
			m, _ := c.(map[string]any)
			name, _ := m["name"].(string)
			if sc, _ := m["securityContext"].(map[string]any); sc != nil {
				if v, _ := sc["privileged"].(bool); v {
					out = append(out, "container "+name+" is privileged")
				}
				if v, _ := sc["allowPrivilegeEscalation"].(bool); v {
					out = append(out, "container "+name+" allows privilege escalation")
				}
				if caps, _ := sc["capabilities"].(map[string]any); caps != nil {
					adds, _ := caps["add"].([]any)
					for _, a := range adds {
						if s, _ := a.(string); s != "NET_BIND_SERVICE" {
							out = append(out, fmt.Sprintf("container %s adds capability %v", name, a))
						}
					}
				}
			}
			ports, _ := m["ports"].([]any)
			for _, p := range ports {
				if pm, _ := p.(map[string]any); pm != nil && pm["hostPort"] != nil {
					out = append(out, "container "+name+" uses a hostPort")
				}
			}
		}
	}
	sort.Strings(out)
	return out
}
