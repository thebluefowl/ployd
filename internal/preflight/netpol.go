// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
)

// NetworkPolicy proves the CNI enforces NetworkPolicy. In a temporary
// namespace it starts a server pod and:
//
//  1. a client pod must reach it (baseline: pod networking and the probe work);
//  2. after a deny-all ingress policy selects the server, a second client
//     pod must be refused (several dials in a row, within ProbeTimeout).
//
// The namespace is deleted afterwards. Both pods run the preflight image
// (Image) with its "serve" and "probe" commands.
type NetworkPolicy struct {
	Client     kubernetes.Interface
	Image      string
	PullPolicy corev1.PullPolicy
	// ProbeTimeout bounds each client pod's run (default 90s).
	ProbeTimeout time.Duration
	// Poll is how often pod status is read (default 1s).
	Poll time.Duration
	// Labels go on the namespace and pods (e.g. the release).
	Labels map[string]string
	// Suffix names the namespace (default random); tests set it.
	Suffix string
}

func (*NetworkPolicy) Name() string  { return "networkpolicy" }
func (*NetworkPolicy) Title() string { return "NetworkPolicy enforced" }

const (
	probePort = 8080
	// ProbeNamespacePrefix starts the temporary namespace's name.
	ProbeNamespacePrefix = "ployd-preflight-"
	probeRoleLabel       = "ployd.dev/preflight-role"
)

func (c *NetworkPolicy) Run(ctx context.Context) Result {
	if c.Image == "" {
		return fail("no probe image (--probe-image)")
	}
	if c.ProbeTimeout <= 0 {
		c.ProbeTimeout = 90 * time.Second
	}
	if c.Poll <= 0 {
		c.Poll = time.Second
	}
	suffix := c.Suffix
	if suffix == "" {
		var b [3]byte
		_, _ = rand.Read(b[:])
		suffix = hex.EncodeToString(b[:])
	}
	ns := ProbeNamespacePrefix + suffix
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "ployd",
		"app.kubernetes.io/part-of":    "ployd",
		"app.kubernetes.io/component":  "preflight",
	}
	for k, v := range c.Labels {
		labels[k] = v
	}
	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: merge(labels, map[string]string{
		"pod-security.kubernetes.io/enforce": "restricted",
	})}}
	if _, err := c.Client.CoreV1().Namespaces().Create(ctx, nsObj, metav1.CreateOptions{}); err != nil {
		return fail("creating the probe namespace: " + err.Error())
	}
	defer func() {
		// Background deletion: the namespace's pods go with it.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = c.Client.CoreV1().Namespaces().Delete(dctx, ns, metav1.DeleteOptions{PropagationPolicy: ptrTo(metav1.DeletePropagationBackground)})
	}()

	pods := c.Client.CoreV1().Pods(ns)
	server := c.pod("server", labels, []string{"serve", "--addr", ":" + strconv.Itoa(probePort)})
	server.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: probePort, Protocol: corev1.ProtocolTCP}}
	server.Spec.Containers[0].ReadinessProbe = &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(probePort)}},
		PeriodSeconds: 1,
	}
	if _, err := pods.Create(ctx, server, metav1.CreateOptions{}); err != nil {
		return fail("creating the probe server pod: " + err.Error())
	}
	ip, err := c.waitReady(ctx, ns, server.Name)
	if err != nil {
		return fail("the probe server pod did not start: "+err.Error(), c.podNote(ctx, ns, server.Name))
	}
	addr := fmt.Sprintf("%s:%d", ip, probePort)

	// 1. Baseline: without a policy the client must connect.
	if out, err := c.runClient(ctx, ns, "client-open", labels, addr, false); err != nil {
		return fail("a pod could not reach another pod with no NetworkPolicy in place, so enforcement cannot be tested: "+err.Error(), out)
	}

	// 2. Deny all ingress to the server.
	deny := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "deny-server-ingress", Namespace: ns, Labels: labels},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{probeRoleLabel: "server"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		},
	}
	if _, err := c.Client.NetworkingV1().NetworkPolicies(ns).Create(ctx, deny, metav1.CreateOptions{}); err != nil {
		return fail("creating the deny policy: " + err.Error())
	}
	out, err := c.runClient(ctx, ns, "client-denied", labels, addr, true)
	if err != nil {
		return fail("the CNI does not enforce NetworkPolicy: a pod still reached a pod that a deny-all ingress policy selects. Ployd isolates tenants with NetworkPolicy and refuses to install; use a CNI that enforces it (Calico, Cilium, kindnet 0.24+, a cloud CNI with policy enabled)",
			err.Error(), out)
	}
	return pass("a deny-all ingress policy blocked pod-to-pod traffic", "temporary namespace "+ns)
}

func merge(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func (c *NetworkPolicy) pod(role string, labels map[string]string, args []string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: role, Labels: merge(labels, map[string]string{probeRoleLabel: role})},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  ptrTo(false),
			TerminationGracePeriodSeconds: ptrTo[int64](1),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptrTo(true),
				RunAsUser:      ptrTo[int64](65532),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			// Run anywhere, builder nodes included.
			Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:            "probe",
				Image:           c.Image,
				ImagePullPolicy: c.PullPolicy,
				Args:            args,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptrTo(false),
					ReadOnlyRootFilesystem:   ptrTo(true),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				Resources: corev1.ResourceRequirements{},
			}},
		},
	}
}

// runClient starts a probe pod and waits for it to finish; nil when it
// saw what it expected. out is the pod's log (or a status note).
func (c *NetworkPolicy) runClient(ctx context.Context, ns, name string, labels map[string]string, addr string, expectBlocked bool) (string, error) {
	args := []string{"probe", "--addr", addr, "--timeout", c.ProbeTimeout.String()}
	if expectBlocked {
		args = append(args, "--expect", "blocked")
	} else {
		args = append(args, "--expect", "open")
	}
	p := c.pod(name, labels, args)
	if _, err := c.Client.CoreV1().Pods(ns).Create(ctx, p, metav1.CreateOptions{}); err != nil {
		return "", fmt.Errorf("creating pod %s: %w", name, err)
	}
	// The pod's own timeout plus time to pull and start.
	deadline := time.Now().Add(c.ProbeTimeout + 2*time.Minute)
	for {
		got, err := c.Client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			switch got.Status.Phase {
			case corev1.PodSucceeded:
				return c.logs(ctx, ns, name), nil
			case corev1.PodFailed:
				return c.logs(ctx, ns, name), fmt.Errorf("probe pod %s: %s", name, exitNote(got))
			}
		}
		if time.Now().After(deadline) {
			return c.podNote(ctx, ns, name), fmt.Errorf("probe pod %s did not finish in time", name)
		}
		select {
		case <-ctx.Done():
			return c.podNote(ctx, ns, name), ctx.Err()
		case <-time.After(c.Poll):
		}
	}
}

func exitNote(p *corev1.Pod) string {
	for _, s := range p.Status.ContainerStatuses {
		if t := s.State.Terminated; t != nil {
			if t.ExitCode == ProbeUnexpected {
				return "did not see the expected outcome"
			}
			return fmt.Sprintf("exited %d (%s)", t.ExitCode, t.Reason)
		}
	}
	return "failed"
}

func (c *NetworkPolicy) waitReady(ctx context.Context, ns, name string) (string, error) {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		p, err := c.Client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			if p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
				return "", fmt.Errorf("pod ended (%s)", p.Status.Phase)
			}
			if p.Status.PodIP != "" && podReady(p) {
				return p.Status.PodIP, nil
			}
		}
		if time.Now().After(deadline) {
			return "", errors.New("not ready after 3 minutes")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(c.Poll):
		}
	}
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// logs returns the pod's last lines (empty if they cannot be read).
func (c *NetworkPolicy) logs(ctx context.Context, ns, name string) string {
	req := c.Client.CoreV1().Pods(ns).GetLogs(name, &corev1.PodLogOptions{TailLines: ptrTo[int64](6)})
	rc, err := req.Stream(ctx)
	if err != nil {
		return ""
	}
	defer rc.Close()
	b, _ := io.ReadAll(io.LimitReader(rc, 4096))
	return strings.TrimSpace(strings.ReplaceAll(string(b), "\n", " | "))
}

// podNote says why a pod is stuck (waiting reason, e.g. ErrImagePull).
func (c *NetworkPolicy) podNote(ctx context.Context, ns, name string) string {
	p, err := c.Client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err.Error()
	}
	for _, s := range p.Status.ContainerStatuses {
		if w := s.State.Waiting; w != nil {
			return fmt.Sprintf("pod %s: %s %s", name, w.Reason, w.Message)
		}
	}
	return fmt.Sprintf("pod %s: phase %s", name, p.Status.Phase)
}

func ptrTo[T any](v T) *T { return &v }
