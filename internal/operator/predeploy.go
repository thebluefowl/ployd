// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/build/logs"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// Pre-deploy command (WP-30, main.md "Pre-deploy command"): ployd.toml
// `[deploy] pre = "npm run migrate"` runs once per deploy on the new
// release's image, with the environment's runtime env (the same Secret its
// pods get), before the rollout starts. A non-zero exit or a timeout fails
// the deploy (deploy.failed, reason pre_deploy_failed) and the previous
// release keeps serving: nothing of the new release is rendered until the
// command succeeded.
//
// It runs as a Job (one pod, no retry: "once") named pre-<release CR> in the
// environment's namespace, owned by the Environment. Its pod deliberately
// does NOT carry the ployd.dev/environment label: the app Service selects
// pods by that label alone, so a running pre pod would otherwise receive
// traffic and be counted in the rollout. When the Job ends the operator
// stores its whole output in object storage (logs/pre-<release-id>.txt),
// writes deploy.pre.finished once (with the end of the output, runtime env
// values masked) and marks the Job recorded. The outcome is also kept in
// the events table, so a Job deleted by hand is never run twice.
//
// Rollbacks skip it: a rollback re-points to an older image whose
// migrations already ran, and the database stays as the newer release left
// it (UC1 keeps current env values for the same reason). Promotions run it,
// since they deploy a build to a new environment.

// Pre-deploy names and defaults.
const (
	// LabelComponent marks objects that are part of a deploy but not of the
	// app (the pre-deploy Job and its pod).
	LabelComponent = "ployd.dev/component"
	// ComponentPreDeploy is LabelComponent's value on the pre-deploy Job.
	ComponentPreDeploy = "pre-deploy"
	// AnnotationPreRecorded on the Job: its outcome was stored and the
	// event written; the value is the deploy.pre.finished status.
	AnnotationPreRecorded = "ployd.dev/pre-deploy-recorded"
	// AnnotationPreMessage on the Job: why it failed, for deploy.failed.
	AnnotationPreMessage = "ployd.dev/pre-deploy-message"
	// PreContainer is the Job's container.
	PreContainer = "pre"
	// DefaultPreDeployTimeout is used when ployd.toml sets no
	// deploy.pre_timeout.
	DefaultPreDeployTimeout = 10 * time.Minute
	// ReasonPreDeployFailed is deploy.failed's reason.
	ReasonPreDeployFailed = "pre_deploy_failed"
	// preLogTail is how much of the output goes into the event.
	preLogTail = 8 << 10
	// defaultMaxPreLog bounds the output read and stored.
	defaultMaxPreLog = 4 << 20
	// preDeadlineSlack is how long past its deadline a Job that never
	// reported an end is given before the operator calls it timed out.
	preDeadlineSlack = 2 * time.Minute
)

// deploy.pre.finished statuses.
const (
	PreSucceeded = "succeeded"
	PreFailed    = "failed"
	PreTimedOut  = "timed_out"
)

// PodLogs reads a finished pre-deploy Job's output and its exit code (nil
// when the pod is gone or never ran).
type PodLogs interface {
	JobOutput(ctx context.Context, namespace, job string, limitBytes int64) (out []byte, exitCode *int32, err error)
}

// LogStore keeps the whole output (object storage).
type LogStore interface {
	Put(ctx context.Context, key string, body []byte, contentType string) error
}

// PreDeployConfig configures the pre-deploy command.
type PreDeployConfig struct {
	// DefaultTimeout when ployd.toml sets none (default 10 min).
	DefaultTimeout time.Duration
	// PodLogs reads the Job's output; nil records the outcome only.
	PodLogs PodLogs
	// Logs stores the output; nil keeps only the end, in the event.
	Logs LogStore
	// MaxLogBytes bounds the output read (default 4 MiB).
	MaxLogBytes int64
}

// PreDeployer runs releases' pre-deploy commands (the PreDeploy hook).
type PreDeployer struct {
	// Client creates, patches and deletes Jobs; Reader reads Jobs and
	// Secrets straight from the API server (neither is cached).
	Client client.Client
	Reader client.Reader
	Store  *Store
	Config PreDeployConfig
	Now    func() time.Time
}

// PreDeployLogKey is where a release's pre-deploy output is stored.
func PreDeployLogKey(releaseID string) string { return "logs/pre-" + releaseID + ".txt" }

// PreDeployJobName names the Job of a release CR.
func PreDeployJobName(releaseCR string) string { return "pre-" + releaseCR }

// PreDeployOf reads deploy.pre and deploy.pre_timeout from a release's
// resolved config ("" when it has no pre command).
func PreDeployOf(rel *v1alpha1.Release, def time.Duration) (string, time.Duration) {
	if def <= 0 {
		def = DefaultPreDeployTimeout
	}
	if rel == nil || rel.Spec.ResolvedConfig == nil || len(rel.Spec.ResolvedConfig.Raw) == 0 {
		return "", def
	}
	var cfg struct {
		Deploy struct {
			Pre        string `json:"pre"`
			PreTimeout string `json:"pre_timeout"`
		} `json:"deploy"`
	}
	if json.Unmarshal(rel.Spec.ResolvedConfig.Raw, &cfg) != nil {
		return "", def
	}
	t := def
	if d, err := time.ParseDuration(cfg.Deploy.PreTimeout); err == nil && d > 0 {
		t = d
	}
	return strings.TrimSpace(cfg.Deploy.Pre), t
}

func (p *PreDeployer) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Run implements workload.Hooks.PreDeploy.
func (p *PreDeployer) Run(ctx context.Context, in workload.Input) (bool, error) {
	rel := in.Release
	if rel == nil || rel.Spec.Source == v1alpha1.SourceRollback {
		return true, nil
	}
	cmd, timeout := PreDeployOf(rel, p.Config.DefaultTimeout)
	if cmd == "" || in.Features.SQLite {
		// A SQLite app's database lives only in its pod: the command runs
		// there, as an init container of the new pod (workload.SQLite).
		return true, nil
	}
	env := in.Environment
	name := PreDeployJobName(rel.Name)
	var job batchv1.Job
	err := p.Reader.Get(ctx, types.NamespacedName{Namespace: env.Namespace, Name: name}, &job)
	switch {
	case apierrors.IsNotFound(err):
		// Already ran (the Job was deleted afterwards)? Never run it twice.
		status, msg, found, err := p.Store.PreDeployOutcome(ctx, rel.Spec.ID)
		if err != nil {
			return false, err
		}
		if found {
			return outcome(status, msg)
		}
		if err := p.pruneJobs(ctx, env, rel.Spec.ID); err != nil {
			return false, err
		}
		if in.Release.Spec.Workload.NodeServer == nil || in.Release.Spec.Workload.NodeServer.Image == "" {
			return false, &workload.PreDeployError{Message: "the release has no image to run the pre-deploy command on"}
		}
		j := preDeployJob(in, name, cmd, timeout)
		t := true
		j.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Environment",
			Name: env.Name, UID: env.UID, Controller: &t, BlockOwnerDeletion: &t}}
		if err := p.Client.Create(ctx, j); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		log.FromContext(ctx).Info("pre-deploy command started", "release", rel.Spec.ID, "job", name)
		return false, nil
	case err != nil:
		return false, err
	}
	if st := job.Annotations[AnnotationPreRecorded]; st != "" {
		return outcome(st, job.Annotations[AnnotationPreMessage])
	}
	status, ended := jobOutcome(&job)
	if !ended {
		start := job.CreationTimestamp.Time
		if job.Status.StartTime != nil {
			start = job.Status.StartTime.Time
		}
		if p.now().Before(start.Add(timeout + preDeadlineSlack)) {
			return false, nil
		}
		status = PreTimedOut // the Job controller never said so: stop waiting
	}
	return p.record(ctx, in, &job, cmd, timeout, status)
}

// outcome turns a recorded status into the hook's answer.
func outcome(status, msg string) (bool, error) {
	if status == PreSucceeded {
		return true, nil
	}
	if msg == "" {
		msg = "the pre-deploy command " + strings.ReplaceAll(status, "_", " ")
	}
	return false, &workload.PreDeployError{Message: msg}
}

// jobOutcome reads a Job's terminal condition.
func jobOutcome(j *batchv1.Job) (string, bool) {
	for _, c := range j.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return PreSucceeded, true
		case batchv1.JobFailed:
			if c.Reason == batchv1.JobReasonDeadlineExceeded {
				return PreTimedOut, true
			}
			return PreFailed, true
		}
	}
	return "", false
}

// record stores the output, writes deploy.pre.finished once and marks the
// Job, then answers the hook.
func (p *PreDeployer) record(ctx context.Context, in workload.Input, job *batchv1.Job, cmd string,
	timeout time.Duration, status string) (bool, error) {
	rel := in.Release
	logger := log.FromContext(ctx)
	var out []byte
	var exit *int32
	if p.Config.PodLogs != nil {
		limit := p.Config.MaxLogBytes
		if limit <= 0 {
			limit = defaultMaxPreLog
		}
		var err error
		if out, exit, err = p.Config.PodLogs.JobOutput(ctx, job.Namespace, job.Name, limit); err != nil {
			logger.Info("pre-deploy output could not be read", "job", job.Name, "err", err.Error())
			out = []byte(fmt.Sprintf("[ployd] the output could not be read: %v\n", err))
		}
	}
	if status == PreSucceeded && exit != nil && *exit != 0 {
		status = PreFailed
	}
	out = p.redact(ctx, in, out)
	header := fmt.Sprintf("[ployd] pre-deploy command of %s: %s\n", rel.Spec.ID, cmd)
	footer := "[ployd] " + describe(status, exit, timeout) + "\n"
	whole := append(append([]byte(header), out...), footer...)

	logKey := ""
	if p.Config.Logs != nil {
		key := PreDeployLogKey(rel.Spec.ID)
		if err := p.Config.Logs.Put(ctx, key, whole, "text/plain; charset=utf-8"); err != nil {
			logger.Info("pre-deploy output could not be stored", "key", key, "err", err.Error())
		} else {
			logKey = key
		}
	}
	tail, truncated := whole, false
	if len(tail) > preLogTail {
		tail, truncated = tail[len(tail)-preLogTail:], true
		if i := bytes.IndexByte(tail, '\n'); i >= 0 && i < len(tail)-1 {
			tail = tail[i+1:]
		}
	}
	start := job.CreationTimestamp.Time
	if job.Status.StartTime != nil {
		start = job.Status.StartTime.Time
	}
	end := p.now()
	if job.Status.CompletionTime != nil {
		end = job.Status.CompletionTime.Time
	}
	relRow, err := p.Store.Release(ctx, rel.Spec.ID)
	if err != nil {
		return false, err
	}
	msg := ""
	if status != PreSucceeded {
		msg = describe(status, exit, timeout)
		if l := lastLine(out); l != "" {
			msg += ": " + l
		}
	}
	if _, err := p.Store.RecordPreDeploy(ctx, PreDeployRecord{TeamID: in.TeamID, ProjectID: in.ProjectID,
		EnvironmentID: in.Environment.Spec.ID, Release: relRow, Status: status, Command: cmd, ExitCode: exit,
		Duration: max(end.Sub(start), 0), LogKey: logKey, Log: strings.ToValidUTF8(string(tail), "?"),
		LogTruncated: truncated}); err != nil {
		return false, err
	}
	patch := client.MergeFrom(job.DeepCopy())
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[AnnotationPreRecorded] = status
	if msg != "" {
		job.Annotations[AnnotationPreMessage] = msg
	}
	if err := p.Client.Patch(ctx, job, patch); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if status == PreTimedOut {
		// A Job that outlived its deadline unnoticed is stopped.
		bg := metav1.DeletePropagationBackground
		_ = p.Client.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &bg})
	}
	logger.Info("pre-deploy command finished", "release", rel.Spec.ID, "status", status)
	return outcome(status, msg)
}

func describe(status string, exit *int32, timeout time.Duration) string {
	switch status {
	case PreSucceeded:
		return "the pre-deploy command succeeded"
	case PreTimedOut:
		if timeout <= 0 {
			return "the pre-deploy command did not finish in time"
		}
		return "the pre-deploy command did not finish within " + timeout.String()
	}
	if exit != nil {
		return "the pre-deploy command exited " + strconv.Itoa(int(*exit))
	}
	return "the pre-deploy command failed"
}

func lastLine(b []byte) string {
	s := strings.TrimSpace(strings.ToValidUTF8(string(b), "?"))
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[i+1:])
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// redact masks the environment's runtime env values in the output.
func (p *PreDeployer) redact(ctx context.Context, in workload.Input, out []byte) []byte {
	if in.EnvSecret == "" || len(out) == 0 {
		return out
	}
	var sec corev1.Secret
	if err := p.Reader.Get(ctx, types.NamespacedName{Namespace: in.Environment.Namespace, Name: in.EnvSecret}, &sec); err != nil {
		return out
	}
	vals := make([]string, 0, len(sec.Data))
	for _, v := range sec.Data {
		vals = append(vals, string(v))
	}
	return logs.NewRedactor(vals...).Redact(out)
}

// pruneJobs deletes the environment's pre-deploy Jobs of other releases
// (one superseded mid-run stops; finished ones are no longer needed: their
// outcome is in the events table).
func (p *PreDeployer) pruneJobs(ctx context.Context, env *v1alpha1.Environment, keepRelease string) error {
	var jobs batchv1.JobList
	if err := p.Reader.List(ctx, &jobs, client.InNamespace(env.Namespace), client.MatchingLabels{
		v1alpha1.LabelEnvironment: env.Spec.ID, LabelComponent: ComponentPreDeploy}); err != nil {
		return err
	}
	bg := metav1.DeletePropagationBackground
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if j.Labels[v1alpha1.LabelRelease] == keepRelease || j.DeletionTimestamp != nil {
			continue
		}
		if err := p.Client.Delete(ctx, j, &client.DeleteOptions{PropagationPolicy: &bg}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// preDeployJob renders the Job.
func preDeployJob(in workload.Input, name, cmd string, timeout time.Duration) *batchv1.Job {
	env, rel := in.Environment, in.Release
	ns := rel.Spec.Workload.NodeServer
	jobLabels := workload.Labels(in, rel.Spec.ID)
	jobLabels[LabelComponent] = ComponentPreDeploy
	podLabels := map[string]string{LabelComponent: ComponentPreDeploy}
	for k, v := range jobLabels {
		if k != v1alpha1.LabelEnvironment { // see the package comment: Services select on it
			podLabels[k] = v
		}
	}
	mem := in.MemoryMiB
	if mem <= 0 {
		mem = 512
	}
	port := ns.Port
	if port == 0 {
		port = workload.DefaultPort
	}
	deadline := max(int64(timeout/time.Second), 1)
	c := corev1.Container{
		Name:    PreContainer,
		Image:   ns.Image,
		Command: []string{"/bin/sh", "-c", cmd},
		Env: []corev1.EnvVar{{Name: "PORT", Value: strconv.Itoa(int(port))}, {Name: "PLOYD_PRE_DEPLOY", Value: "1"}, workload.HomeEnv,
			{Name: "PLOYD_RELEASE_ID", Value: rel.Spec.ID}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"),
				corev1.ResourceMemory: *resource.NewQuantity(int64(mem)<<20, resource.BinarySI)},
			Limits: corev1.ResourceList{corev1.ResourceMemory: *resource.NewQuantity(int64(mem)<<20, resource.BinarySI)},
		},
		SecurityContext:          workload.RestrictedContainer(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
	if in.EnvSecret != "" {
		c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: in.EnvSecret}}}}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: name, Labels: jobLabels},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr(int32(0)),
			ActiveDeadlineSeconds: ptr(deadline),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec: corev1.PodSpec{
					RestartPolicy:                 corev1.RestartPolicyNever,
					Containers:                    []corev1.Container{c},
					SecurityContext:               workload.RestrictedPod(),
					AutomountServiceAccountToken:  ptr(false),
					EnableServiceLinks:            ptr(false),
					TerminationGracePeriodSeconds: ptr(int64(30)),
				},
			},
		},
	}
}

func ptr[T any](v T) *T { return &v }
