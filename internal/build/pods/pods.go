// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package pods runs builds as Kubernetes pods: one pod per build (decided
// D15) in the builds namespace, with its own CPU and memory limits, no
// service account token, a non-root restricted security context, and the
// build's secrets (source token, object storage keys, build-time env vars)
// only as files from a per-build Secret owned by the pod.
//
// The scheduler talks to Runner; Kube is the real one and tests use fakes.
package pods

import (
	"context"
	"io"
	"time"
)

// S3 is the object storage the build's ployd-sync writes to.
type S3 struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
}

// Spec is one attempt of one build.
type Spec struct {
	BuildID       string
	ReleaseID     string
	TeamID        string
	ProjectID     string
	EnvironmentID string // may be empty
	Attempt       int    // 1, then 2 for the retry
	Image         string
	// Plan is the resolved plan.Plan as JSON (not secret).
	Plan      string
	SourceURL string
	// Token reads the source tarball (a short-lived installation token).
	Token string
	// BuildEnv is the build-time env vars; nil for fork builds, which never
	// get the project's secrets.
	BuildEnv  map[string]string
	S3        S3
	CPU       string // request, e.g. "1"
	CPULimit  string // e.g. "2"; empty means no CPU limit
	MemoryMiB int    // request = limit
	Timeout   time.Duration
	// AvoidNodes are nodes the build must not run on (a lost builder).
	AvoidNodes []string
	// Command replaces the builder image's driver (isolation tests run
	// probes in a real build pod); empty runs ployd-build-agent.
	Command []string
	// ServerImage is set for node-server builds (WP-13): the pod gets a
	// rootless BuildKit sidecar that builds and pushes the image.
	ServerImage *ServerImage
}

// ServerImage is where a server build pushes its image.
type ServerImage struct {
	// Ref is the repository:tag pushed to, e.g.
	// ployd-registry.ployd-system:5000/<team>/<project>:<release-id>.
	Ref string
	// Insecure pushes over plain HTTP (the bundled dev registry).
	Insecure bool
	// AuthSecret names a kubernetes.io/dockerconfigjson Secret in the
	// builds namespace with push credentials (an external registry); its
	// config.json is mounted for buildctl only.
	AuthSecret string
}

// Phase is where an attempt stands.
type Phase string

// Phases.
const (
	Pending   Phase = "pending"
	Running   Phase = "running"
	Succeeded Phase = "succeeded"
	Failed    Phase = "failed"
	// Lost means the builder went away (pod evicted or deleted, node gone):
	// the build did not fail on its own and is retried once elsewhere.
	Lost Phase = "lost"
)

// Failure reasons (events.schema.json build.failed reason).
const (
	ReasonError       = "error"
	ReasonOutOfMemory = "out_of_memory"
	ReasonTimedOut    = "timed_out"
	ReasonLost        = "builder_lost"
)

// State is an attempt's state.
type State struct {
	Phase    Phase
	Node     string
	Reason   string // for Failed and Lost
	Message  string
	ExitCode int32
	// Result is the build container's termination message on success:
	// the agent's JSON result (the pushed image digest for servers).
	Result string
}

// Runner starts and watches build pods.
type Runner interface {
	// Start creates the attempt's pod (and its Secret); calling it again for
	// the same attempt returns the existing pod. It returns the pod name.
	Start(ctx context.Context, s Spec) (string, error)
	// State reports the pod's state.
	State(ctx context.Context, pod string) (State, error)
	// Logs streams the build container's output. With follow it lasts until
	// the container exits; it errors while the container has not started.
	Logs(ctx context.Context, pod string, follow bool) (io.ReadCloser, error)
	// Delete removes every pod (and Secret) of the build.
	Delete(ctx context.Context, buildID string) error
}
