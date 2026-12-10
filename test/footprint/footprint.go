// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package footprint adds up the idle resource requests of an install
// profile (WP-10): from rendered manifests (helm template), from the
// prerequisites' declared sizes (hack/prereqs/<profile>.env) and from the
// pods running on a live cluster. The committed baseline
// (charts/ployd/footprint/<profile>.json) and the documented floor are
// checked against these sums by this package's tests and the e2e suite.
package footprint

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// Requests is CPU in millicores and memory in MiB (rounded up).
type Requests struct {
	CPUMilli int64 `json:"cpuMilli"`
	MemoryMi int64 `json:"memoryMi"`
}

// Add returns r + o.
func (r Requests) Add(o Requests) Requests {
	return Requests{CPUMilli: r.CPUMilli + o.CPUMilli, MemoryMi: r.MemoryMi + o.MemoryMi}
}

// Times returns r * n.
func (r Requests) Times(n int64) Requests {
	return Requests{CPUMilli: r.CPUMilli * n, MemoryMi: r.MemoryMi * n}
}

func (r Requests) String() string {
	return fmt.Sprintf("%dm CPU, %dMi memory", r.CPUMilli, r.MemoryMi)
}

// Within reports whether r exceeds limit grown by tolerance (0.10 = 10%),
// naming each resource that does.
func (r Requests) Within(limit Requests, tolerance float64) []string {
	var over []string
	if float64(r.CPUMilli) > float64(limit.CPUMilli)*(1+tolerance) {
		over = append(over, fmt.Sprintf("CPU %dm > %dm", r.CPUMilli, limit.CPUMilli))
	}
	if float64(r.MemoryMi) > float64(limit.MemoryMi)*(1+tolerance) {
		over = append(over, fmt.Sprintf("memory %dMi > %dMi", r.MemoryMi, limit.MemoryMi))
	}
	return over
}

// Component is one line of a footprint: a workload (replicas included).
type Component struct {
	Name     string `json:"name"`
	Replicas int64  `json:"replicas"`
	Requests
}

// Footprint is a set of components and their total.
type Footprint struct {
	Components []Component `json:"components"`
	Total      Requests    `json:"total"`
}

func (f *Footprint) add(c Component) {
	f.Components = append(f.Components, c)
	f.Total = f.Total.Add(c.Requests)
}

func (f *Footprint) sort() {
	sort.Slice(f.Components, func(i, j int) bool { return f.Components[i].Name < f.Components[j].Name })
}

// Merge returns the components of both.
func Merge(fs ...Footprint) Footprint {
	var out Footprint
	for _, f := range fs {
		for _, c := range f.Components {
			out.add(c)
		}
	}
	out.sort()
	return out
}

func milli(q resource.Quantity) int64 { return q.MilliValue() }

func mebi(q resource.Quantity) int64 {
	b := q.Value()
	return (b + (1<<20 - 1)) >> 20
}

// ParseRequests reads a CPU and a memory quantity ("100m", "128Mi").
func ParseRequests(cpu, memory string) (Requests, error) {
	var r Requests
	if cpu != "" {
		q, err := resource.ParseQuantity(cpu)
		if err != nil {
			return r, fmt.Errorf("cpu %q: %w", cpu, err)
		}
		r.CPUMilli = milli(q)
	}
	if memory != "" {
		q, err := resource.ParseQuantity(memory)
		if err != nil {
			return r, fmt.Errorf("memory %q: %w", memory, err)
		}
		r.MemoryMi = mebi(q)
	}
	return r, nil
}

func fromList(l corev1.ResourceList) Requests {
	var r Requests
	if q, ok := l[corev1.ResourceCPU]; ok {
		r.CPUMilli = milli(q)
	}
	if q, ok := l[corev1.ResourceMemory]; ok {
		r.MemoryMi = mebi(q)
	}
	return r
}

func maxReq(a, b Requests) Requests {
	return Requests{CPUMilli: max(a.CPUMilli, b.CPUMilli), MemoryMi: max(a.MemoryMi, b.MemoryMi)}
}

// PodRequests is what the scheduler reserves for a pod: the sum of its
// containers and sidecars (init containers that keep running), or the
// largest plain init container if that is more, plus the pod's overhead.
func PodRequests(spec corev1.PodSpec) Requests {
	var sum, sidecars, init Requests
	for _, c := range spec.Containers {
		sum = sum.Add(fromList(c.Resources.Requests))
	}
	for _, c := range spec.InitContainers {
		r := fromList(c.Resources.Requests)
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecars = sidecars.Add(r)
			continue
		}
		// A plain init container runs beside the sidecars started before it;
		// counting all of them is an upper bound.
		init = maxReq(init, r.Add(sidecars))
	}
	return maxReq(sum.Add(sidecars), init).Add(fromList(spec.Overhead))
}

type meta struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
}

// cnpgCluster is the part of a CloudNativePG Cluster that sizes its pods.
type cnpgCluster struct {
	Spec struct {
		Instances int64                       `json:"instances"`
		Resources corev1.ResourceRequirements `json:"resources"`
		// Plugins: barman-cloud adds a sidecar to every instance pod.
		Plugins []struct {
			Name       string            `json:"name"`
			Parameters map[string]string `json:"parameters"`
		} `json:"plugins"`
	} `json:"spec"`
}

// barmanObjectStore is the part of a barman-cloud ObjectStore that sizes
// the sidecar the plugin injects into the instance pods of a Cluster that
// uses it.
type barmanObjectStore struct {
	Spec struct {
		InstanceSidecarConfiguration struct {
			Resources corev1.ResourceRequirements `json:"resources"`
		} `json:"instanceSidecarConfiguration"`
	} `json:"spec"`
}

// Rendered adds up the workloads in a stream of YAML documents (helm
// template output): Deployments, StatefulSets and ReplicaSets times their
// replicas, DaemonSets times nodes, bare Pods, and CloudNativePG Clusters
// times their instances, each instance with the barman-cloud sidecar of
// the ObjectStore its plugin names (backup.sidecar.resources). Helm hooks,
// Jobs and CronJobs are not idle and are left out.
func Rendered(r io.Reader, nodes int64) (Footprint, error) {
	var f Footprint
	// Sidecar requests by namespace/ObjectStore, and the Clusters waiting
	// for them (the two can come in either order).
	sidecars := map[string]Requests{}
	type pending struct {
		c     Component
		pod   Requests
		ns    string
		store []string
	}
	var clusters []pending
	dec := utilyaml.NewYAMLReader(bufio.NewReader(r))
	for {
		doc, err := dec.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return f, err
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		var m meta
		if err := yaml.Unmarshal(doc, &m); err != nil {
			return f, fmt.Errorf("reading a document: %w", err)
		}
		if m.Kind == "" || m.Metadata.Annotations["helm.sh/hook"] != "" {
			continue
		}
		name := strings.ToLower(m.Kind) + "/" + m.Metadata.Name
		if m.Metadata.Namespace != "" {
			name = m.Metadata.Namespace + "/" + name
		}
		replicas := int64(1)
		var spec *corev1.PodSpec
		switch m.Kind {
		case "Deployment":
			var o appsv1.Deployment
			if err := yaml.Unmarshal(doc, &o); err != nil {
				return f, fmt.Errorf("%s: %w", name, err)
			}
			if o.Spec.Replicas != nil {
				replicas = int64(*o.Spec.Replicas)
			}
			spec = &o.Spec.Template.Spec
		case "StatefulSet":
			var o appsv1.StatefulSet
			if err := yaml.Unmarshal(doc, &o); err != nil {
				return f, fmt.Errorf("%s: %w", name, err)
			}
			if o.Spec.Replicas != nil {
				replicas = int64(*o.Spec.Replicas)
			}
			spec = &o.Spec.Template.Spec
		case "ReplicaSet":
			var o appsv1.ReplicaSet
			if err := yaml.Unmarshal(doc, &o); err != nil {
				return f, fmt.Errorf("%s: %w", name, err)
			}
			if o.Spec.Replicas != nil {
				replicas = int64(*o.Spec.Replicas)
			}
			spec = &o.Spec.Template.Spec
		case "DaemonSet":
			var o appsv1.DaemonSet
			if err := yaml.Unmarshal(doc, &o); err != nil {
				return f, fmt.Errorf("%s: %w", name, err)
			}
			replicas = nodes
			spec = &o.Spec.Template.Spec
		case "Pod":
			var o corev1.Pod
			if err := yaml.Unmarshal(doc, &o); err != nil {
				return f, fmt.Errorf("%s: %w", name, err)
			}
			spec = &o.Spec
		case "Cluster":
			var o cnpgCluster
			if err := yaml.Unmarshal(doc, &o); err != nil {
				return f, fmt.Errorf("%s: %w", name, err)
			}
			if !strings.HasPrefix(m.APIVersion, "postgresql.cnpg.io/") {
				continue
			}
			replicas = max(o.Spec.Instances, 1)
			p := pending{c: Component{Name: name, Replicas: replicas}, pod: fromList(o.Spec.Resources.Requests), ns: m.Metadata.Namespace}
			for _, pl := range o.Spec.Plugins {
				if pl.Name == barmanPlugin && pl.Parameters["barmanObjectName"] != "" {
					p.store = append(p.store, pl.Parameters["barmanObjectName"])
				}
			}
			clusters = append(clusters, p)
			continue
		case "ObjectStore":
			if !strings.HasPrefix(m.APIVersion, "barmancloud.cnpg.io/") {
				continue
			}
			var o barmanObjectStore
			if err := yaml.Unmarshal(doc, &o); err != nil {
				return f, fmt.Errorf("%s: %w", name, err)
			}
			sidecars[m.Metadata.Namespace+"/"+m.Metadata.Name] = fromList(o.Spec.InstanceSidecarConfiguration.Resources.Requests)
			continue
		default:
			continue
		}
		f.add(Component{Name: name, Replicas: replicas, Requests: PodRequests(*spec).Times(replicas)})
	}
	for _, p := range clusters {
		pod := p.pod
		// One sidecar a pod, whichever ObjectStores the plugin names.
		var side Requests
		for _, s := range p.store {
			side = maxReq(side, sidecars[p.ns+"/"+s])
		}
		p.c.Requests = pod.Add(side).Times(p.c.Replicas)
		f.add(p.c)
	}
	f.sort()
	return f, nil
}

// barmanPlugin is the CNPG-I plugin name of plugin-barman-cloud.
const barmanPlugin = "barman-cloud.cloudnative-pg.io"

// Live adds up the pods of a `kubectl get pods -A -o json` list that are
// running or about to (Succeeded and Failed pods hold nothing), one
// component per namespace, skipping pods for which skip returns true.
func Live(podList []byte, skip func(corev1.Pod) bool) (Footprint, error) {
	var list corev1.PodList
	if err := json.Unmarshal(podList, &list); err != nil {
		return Footprint{}, fmt.Errorf("reading the pod list: %w", err)
	}
	byNS := map[string]*Component{}
	for _, p := range list.Items {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if skip != nil && skip(p) {
			continue
		}
		c := byNS[p.Namespace]
		if c == nil {
			c = &Component{Name: p.Namespace}
			byNS[p.Namespace] = c
		}
		c.Replicas++
		c.Requests = c.Add(PodRequests(p.Spec))
	}
	var f Footprint
	for _, c := range byNS {
		f.add(*c)
	}
	f.sort()
	return f, nil
}

// Env reads a KEY=VALUE file (blank lines and # comments ignored; values
// may be quoted), the format of hack/prereqs/<profile>.env.
func Env(path string) (map[string]string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // a repository file named by the caller
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: not KEY=VALUE", path, i+1)
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out, nil
}

// Prereqs adds up a profile's prerequisites from its env file: each
// <NAME>_CPU / <NAME>_MEMORY pair times <NAME>_REPLICAS (default 1).
// Components the profile does not install are left out: SEAWEEDFS when
// INSTALL_SEAWEEDFS is 0, LOKI and PROMETHEUS unless OBSERVABILITY is lite
// or full, and likewise for INSTALL_ENVOY_GATEWAY (EG_*, ENVOY_*),
// INSTALL_CERT_MANAGER (CM_*), INSTALL_CNPG (CNPG_*) and
// INSTALL_BARMAN_PLUGIN (BARMAN_*).
func Prereqs(env map[string]string) (Footprint, error) {
	var f Footprint
	for k := range env {
		name, ok := strings.CutSuffix(k, "_CPU")
		if !ok {
			continue
		}
		if !installed(env, name) {
			continue
		}
		r, err := ParseRequests(env[name+"_CPU"], env[name+"_MEMORY"])
		if err != nil {
			return f, fmt.Errorf("%s: %w", name, err)
		}
		replicas := int64(1)
		if s, ok := env[name+"_REPLICAS"]; ok {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return f, fmt.Errorf("%s_REPLICAS: %w", name, err)
			}
			replicas = n
		}
		f.add(Component{Name: "prereq/" + strings.ToLower(name), Replicas: replicas, Requests: r.Times(replicas)})
	}
	f.sort()
	return f, nil
}

// installFlag names the env key that turns a component group off.
var installFlag = map[string]string{
	"EG":        "INSTALL_ENVOY_GATEWAY",
	"ENVOY":     "INSTALL_ENVOY_GATEWAY",
	"CM":        "INSTALL_CERT_MANAGER",
	"CNPG":      "INSTALL_CNPG",
	"BARMAN":    "INSTALL_BARMAN_PLUGIN",
	"SEAWEEDFS": "INSTALL_SEAWEEDFS",
}

func installed(env map[string]string, name string) bool {
	group := strings.SplitN(name, "_", 2)[0]
	switch group {
	case "LOKI", "PROMETHEUS":
		o := env["OBSERVABILITY"]
		return o == "lite" || o == "full"
	}
	if flag, ok := installFlag[group]; ok && env[flag] == "0" {
		return false
	}
	return true
}

// Baseline is the committed record of a profile's idle requests.
type Baseline struct {
	Profile string `json:"profile"`
	// Floor is the documented ceiling (charts/ployd/README.md).
	Floor Requests `json:"floor"`
	// Tolerance is how much the total may grow over Total before CI fails.
	Tolerance float64 `json:"tolerance"`
	// Nodes is the node count DaemonSets were multiplied by.
	Nodes int64 `json:"nodes"`
	Footprint
	Note string `json:"note,omitempty"`
}

// ReadBaseline reads a baseline file.
func ReadBaseline(path string) (Baseline, error) {
	var b Baseline
	data, err := os.ReadFile(path) //nolint:gosec // a repository file named by the caller
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(data, &b); err != nil {
		return b, fmt.Errorf("%s: %w", path, err)
	}
	return b, nil
}

// WriteBaseline writes a baseline file (indented, trailing newline).
func WriteBaseline(path string, b Baseline) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644) //nolint:gosec // a committed, world-readable file
}

// Table is a footprint as aligned text, for logs and job summaries.
func Table(f Footprint) string {
	var b strings.Builder
	w := 0
	for _, c := range f.Components {
		w = max(w, len(c.Name))
	}
	for _, c := range f.Components {
		fmt.Fprintf(&b, "%-*s %3dx %6dm %7dMi\n", w, c.Name, c.Replicas, c.CPUMilli, c.MemoryMi)
	}
	fmt.Fprintf(&b, "%-*s      %6dm %7dMi\n", w, "total", f.Total.CPUMilli, f.Total.MemoryMi)
	return b.String()
}
