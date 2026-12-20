// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"
)

// MaxSidecars bounds [[sidecars]].
const MaxSidecars = 8

// Stateful is how a stateful app's volume is made (ployd.toml [stateful]).
type Stateful struct {
	// Size of each replica's volume, e.g. "5Gi".
	Size string `json:"size"`
	// MountPath of the volume in the container.
	MountPath string `json:"mountPath"`
	// Replicas of the StatefulSet; 0 means one.
	Replicas int `json:"replicas,omitempty"`
}

type tomlStateful struct {
	Size      string `toml:"size"`
	MountPath string `toml:"mount_path"`
	Replicas  int    `toml:"replicas"`
}

// Sidecar is one [[sidecars]] entry as resolved.
type Sidecar struct {
	Name string `json:"name"`
	// Image is the reference as written; Pinned is its <repo>@sha256:...
	// (the scheduler fills it after the allowlist check, so a moved tag
	// changes the build key).
	Image       string            `json:"image"`
	Pinned      string            `json:"pinned,omitempty"`
	Command     []string          `json:"command,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Ports       []int             `json:"ports,omitempty"`
	CPU         string            `json:"cpu,omitempty"`
	Memory      string            `json:"memory,omitempty"`
	StartBefore bool              `json:"startBefore,omitempty"`
}

type tomlSidecar struct {
	Name      string            `toml:"name"`
	Image     string            `toml:"image"`
	Command   []string          `toml:"command"`
	Env       map[string]string `toml:"env"`
	Ports     []int             `toml:"ports"`
	Resources struct {
		CPU    string `toml:"cpu"`
		Memory string `toml:"memory"`
	} `toml:"resources"`
	StartBefore bool `toml:"start_before"`
}

var (
	sizeRE        = regexp.MustCompile(`^[1-9][0-9]*(Mi|Gi|Ti)$`)
	mountPathRE   = regexp.MustCompile(`^/[A-Za-z0-9._/-]*$`)
	sidecarNameRE = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,30}[a-z0-9])?$`)
	envNameRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// reservedMounts are paths a volume must not shadow.
	reservedMounts = []string{"/", "/bin", "/boot", "/dev", "/etc", "/lib", "/lib64", "/proc", "/root", "/run", "/sbin", "/sys", "/usr", "/var/run"}
)

// resolveStateful turns a plan that resolved as a node-server (built) or an
// image into a stateful one: same image and [server], plus a volume.
func resolveStateful(p *Plan, t tomlStateful) error {
	if p.Workload != WorkloadNodeServer && p.Workload != WorkloadImage {
		return errors.New("plan: [stateful] needs a server app (a Node server) or an [image]; a worker or static site has nothing to keep files for")
	}
	if p.Next != nil {
		return errors.New("plan: [stateful] does not support Next.js yet; use [image] with a prebuilt image")
	}
	if p.Deploy != nil {
		return errors.New("plan: [deploy] pre is not supported with [stateful]")
	}
	if !sizeRE.MatchString(t.Size) {
		return fmt.Errorf("plan: [stateful] size %q is not a whole number of Mi, Gi or Ti (e.g. \"5Gi\")", t.Size)
	}
	if _, err := resource.ParseQuantity(t.Size); err != nil {
		return fmt.Errorf("plan: [stateful] size %q: %w", t.Size, err)
	}
	m := path.Clean(t.MountPath)
	if !mountPathRE.MatchString(t.MountPath) || m != t.MountPath || slices.Contains(reservedMounts, m) {
		return fmt.Errorf("plan: [stateful] mount_path %q is not a usable absolute path (not /, /etc, /usr, ...)", t.MountPath)
	}
	if t.Replicas < 0 || t.Replicas > 100 {
		return fmt.Errorf("plan: [stateful] replicas %d is not 1-100", t.Replicas)
	}
	p.Workload = WorkloadStateful
	p.Stateful = &Stateful{Size: t.Size, MountPath: m, Replicas: t.Replicas}
	return nil
}

// resolveSidecars checks [[sidecars]]. Registry allowlisting and digest
// pinning happen in the scheduler, which knows the install's allowlist.
func resolveSidecars(p *Plan, ts []tomlSidecar) error {
	if len(ts) == 0 {
		return nil
	}
	if p.Workload == WorkloadManifests || p.Workload == WorkloadHelm {
		return errors.New("plan: [[sidecars]] are for workloads Ployd builds a pod for; a manifests or helm project lists its own containers")
	}
	if p.Workload == WorkloadSPA {
		return errors.New("plan: [[sidecars]] need a server app, worker, [image] or [stateful]; a static site has no pod")
	}
	if len(ts) > MaxSidecars {
		return fmt.Errorf("plan: %d [[sidecars]], at most %d", len(ts), MaxSidecars)
	}
	seen := map[string]bool{"app": true}
	ports := map[int]bool{}
	if p.Server != nil && p.Server.Port > 0 {
		ports[p.Server.Port] = true
	}
	for _, t := range ts {
		if !sidecarNameRE.MatchString(t.Name) || seen[t.Name] {
			return fmt.Errorf("plan: [[sidecars]] name %q is not a unique lowercase name (\"app\" is the main container)", t.Name)
		}
		seen[t.Name] = true
		if _, err := ParseImageRef(t.Image); err != nil {
			return fmt.Errorf("plan: [[sidecars]] %s: %w", t.Name, err)
		}
		s := Sidecar{Name: t.Name, Image: t.Image, Command: t.Command, Env: t.Env, Ports: t.Ports,
			CPU: t.Resources.CPU, Memory: t.Resources.Memory, StartBefore: t.StartBefore}
		for k := range t.Env {
			if !envNameRE.MatchString(k) {
				return fmt.Errorf("plan: [[sidecars]] %s: env name %q is not valid", t.Name, k)
			}
		}
		if len(t.Ports) > 8 {
			return fmt.Errorf("plan: [[sidecars]] %s: at most 8 ports", t.Name)
		}
		for _, port := range t.Ports {
			// One pod, one network namespace: a shared port would fail at start.
			if port < 1 || port > 65535 || ports[port] {
				return fmt.Errorf("plan: [[sidecars]] %s: port %d is invalid or used by another container", t.Name, port)
			}
			ports[port] = true
		}
		for _, q := range []string{s.CPU, s.Memory} {
			if q == "" {
				continue
			}
			if v, err := resource.ParseQuantity(q); err != nil || v.Sign() <= 0 {
				return fmt.Errorf("plan: [[sidecars]] %s: resources %q is not a quantity", t.Name, q)
			}
		}
		p.Sidecars = append(p.Sidecars, s)
	}
	return nil
}
