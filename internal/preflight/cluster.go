// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubeVersion checks the API server's version against a minimum
// (major.minor, e.g. "1.31").
type KubeVersion struct {
	Client kubernetes.Interface
	Min    string
}

func (*KubeVersion) Name() string  { return "kubernetes-version" }
func (*KubeVersion) Title() string { return "Kubernetes version" }

func (c *KubeVersion) Run(context.Context) Result {
	v, err := c.Client.Discovery().ServerVersion()
	if err != nil {
		return fail("reading the server version: " + err.Error())
	}
	have, err := parseMinor(v.Major + "." + v.Minor)
	if err != nil {
		return fail(fmt.Sprintf("unreadable server version %q: %v", v.GitVersion, err))
	}
	want, err := parseMinor(c.Min)
	if err != nil {
		return fail(fmt.Sprintf("bad minimum %q: %v", c.Min, err))
	}
	if cmpVersion(have, want) < 0 {
		return fail(fmt.Sprintf("%s is older than the supported minimum %s", v.GitVersion, c.Min))
	}
	return pass(fmt.Sprintf("%s (minimum %s)", v.GitVersion, c.Min))
}

// parseMinor reads "1.31", "1.31+" (GKE) or "v1.31.2" as [major minor patch].
func parseMinor(s string) ([3]int, error) {
	var out [3]int
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return out, fmt.Errorf("want major.minor[.patch]")
	}
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimRight(p, "+"))
		if err != nil {
			return out, err
		}
		out[i] = n
	}
	return out, nil
}

func cmpVersion(a, b [3]int) int { return slices.Compare(a[:], b[:]) }

// StorageClass checks that a default StorageClass exists (Postgres, the
// registry and the build caches claim volumes without naming a class), and
// that a class named for the build cache exists.
type StorageClass struct {
	Client kubernetes.Interface
	// Named is the build cache's class (build.cache.storageClass); empty
	// means the default.
	Named string
}

func (*StorageClass) Name() string  { return "storage-class" }
func (*StorageClass) Title() string { return "Default StorageClass" }

func isDefaultClass(sc *storagev1.StorageClass) bool {
	return sc.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" ||
		sc.Annotations["storageclass.beta.kubernetes.io/is-default-class"] == "true"
}

func (c *StorageClass) Run(ctx context.Context) Result {
	list, err := c.Client.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fail("listing StorageClasses: " + err.Error())
	}
	var defaults []string
	var named *storagev1.StorageClass
	for i := range list.Items {
		sc := &list.Items[i]
		if isDefaultClass(sc) {
			defaults = append(defaults, fmt.Sprintf("%s (%s)", sc.Name, sc.Provisioner))
		}
		if sc.Name == c.Named {
			named = sc
		}
	}
	if c.Named != "" && named == nil {
		return fail(fmt.Sprintf("the build cache's StorageClass %q does not exist", c.Named))
	}
	switch len(defaults) {
	case 0:
		return fail("no default StorageClass: mark one with the annotation storageclass.kubernetes.io/is-default-class=true",
			fmt.Sprintf("%d StorageClasses exist, none is the default", len(list.Items)))
	case 1:
		return pass(defaults[0])
	default:
		return warn("more than one default StorageClass; Kubernetes picks the newest", defaults...)
	}
}

// BuilderPool looks for nodes reserved for builds (tainted with TaintKey)
// with local NVMe (labelled NVMeLabel=true). Never fails: builds run on
// general nodes without them, only slower and beside app pods.
type BuilderPool struct {
	Client    kubernetes.Interface
	TaintKey  string
	NVMeLabel string
}

func (*BuilderPool) Name() string  { return "builder-pool" }
func (*BuilderPool) Title() string { return "Builder node pool" }

func (c *BuilderPool) Run(ctx context.Context) Result {
	nodes, err := c.Client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return warn("cannot list nodes: " + err.Error())
		}
		return warn("listing nodes: " + err.Error())
	}
	var builders, nvme []string
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if !hasTaint(n, c.TaintKey) {
			continue
		}
		builders = append(builders, n.Name)
		if n.Labels[c.NVMeLabel] == "true" {
			nvme = append(nvme, n.Name)
		}
	}
	switch {
	case len(builders) == 0:
		return warn(fmt.Sprintf("no node is tainted %s: builds share nodes with apps (set build.pod.nodeSelector and tolerations once you add a builder pool)", c.TaintKey),
			fmt.Sprintf("%d nodes checked", len(nodes.Items)))
	case len(nvme) == 0:
		return warn(fmt.Sprintf("%d builder nodes, none labelled %s=true: build caches are slower on network disks", len(builders), c.NVMeLabel),
			builders...)
	case len(nvme) < len(builders):
		return warn(fmt.Sprintf("%d of %d builder nodes have local NVMe (%s=true)", len(nvme), len(builders), c.NVMeLabel), builders...)
	}
	return pass(fmt.Sprintf("%d builder nodes with local NVMe", len(builders)), builders...)
}

func hasTaint(n *corev1.Node, key string) bool {
	for _, t := range n.Spec.Taints {
		if t.Key == key && (t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute) {
			return true
		}
	}
	return false
}
