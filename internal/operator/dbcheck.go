// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/extdb"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// External database reachability tests (WP-23, main.md "External
// databases": "Ployd tests reachability from a pod in the team namespace on
// save and shows the result").
//
// ployd-api sets db_connections.check_requested_at when a connection is
// saved or someone asks for a test. The DBChecker (leader only) polls for
// such rows and runs each test as a Job of one short-lived pod in the
// team's namespace, so the test meets the same PodSecurity (restricted)
// and NetworkPolicies as the team's apps. The pod runs `ployd-operator
// dbcheck` (extdb.RunCheck), which dials through internal/egress and
// writes its result as the container's termination message. It is given
// addresses and the TLS demand only (extdb.Spec), never credentials. The
// checker records the result, unless a newer request came meanwhile (then
// that one is tested), and deletes the Job.

// DB check names and defaults.
const (
	// ComponentDBCheck is LabelComponent's value on a test Job.
	ComponentDBCheck = "db-check"
	// LabelDBConnection names the connection a test Job is for.
	LabelDBConnection = "ployd.dev/db-connection"
	// DBCheckContainer is the test pod's container.
	DBCheckContainer = "check"
	// EnvDBCheckSpec etc. configure the test pod (extdb.RunCheck).
	EnvDBCheckSpec      = extdb.EnvSpec
	EnvDBCheckDenyCIDRs = extdb.EnvDenyCIDRs
	// DefaultDBCheckTimeout bounds one test (the Job's deadline).
	DefaultDBCheckTimeout = 60 * time.Second
	dbCheckSlack          = 90 * time.Second
	dbCheckBatch          = 20
)

// DBChecker runs the reachability tests. It is a manager Runnable that
// needs leader election (the default).
type DBChecker struct {
	// Client creates and deletes Jobs; Reader reads Jobs and Pods
	// uncached.
	Client client.Client
	Reader client.Reader
	Store  *Store
	// EnsureNamespace makes sure the team's namespace (and its policies)
	// exist before a Job goes into it.
	EnsureNamespace func(ctx context.Context, teamID string) error
	// Image runs `dbcheck` (the ployd-operator image). Empty: tests are
	// recorded as not configured.
	Image string
	// DenyCIDRs are further ranges the test refuses (the operator's
	// --blocked-cidrs); private ranges are always refused by egress.
	DenyCIDRs []string
	// Poll (default 2 s) and Timeout (default 60 s).
	Poll    time.Duration
	Timeout time.Duration
	Now     func() time.Time
}

func (c *DBChecker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *DBChecker) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultDBCheckTimeout
	}
	return c.Timeout
}

// Start implements manager.Runnable.
func (c *DBChecker) Start(ctx context.Context) error {
	poll := c.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	logger := log.FromContext(ctx).WithName("dbcheck")
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		if err := c.Tick(ctx); err != nil && ctx.Err() == nil {
			logger.Info("db check pass failed", "err", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Tick advances every requested test by one step.
func (c *DBChecker) Tick(ctx context.Context) error {
	pend, err := c.Store.DB.DBConnections.PendingChecks(ctx, dbCheckBatch)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range pend {
		if err := c.step(ctx, p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DBCheckJobName names the Job of one request of a connection.
func DBCheckJobName(connID string, requested time.Time) string {
	sum := sha256.Sum256([]byte(requested.UTC().Format(time.RFC3339Nano)))
	return "dbcheck-" + CRName(connID) + "-" + hex.EncodeToString(sum[:4])
}

func (c *DBChecker) finish(ctx context.Context, p db.PendingCheck, ok bool, note string) error {
	_, err := c.Store.DB.DBConnections.FinishCheck(ctx, p.ID, *p.CheckRequestedAt, ok, note, c.now())
	return err
}

func (c *DBChecker) step(ctx context.Context, p db.PendingCheck) error {
	if p.CheckRequestedAt == nil {
		return nil
	}
	spec, err := extdb.SpecFor(p.Engine, p.URL, p.TLSMode)
	if err != nil {
		return c.finish(ctx, p, false, "the saved URL cannot be tested: "+err.Error())
	}
	if c.Image == "" {
		return c.finish(ctx, p, false, "reachability tests are not configured on this install (ployd-operator --dbcheck-image)")
	}
	name := DBCheckJobName(p.ID, *p.CheckRequestedAt)
	var job batchv1.Job
	err = c.Reader.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: name}, &job)
	switch {
	case apierrors.IsNotFound(err):
		if c.EnsureNamespace != nil {
			if err := c.EnsureNamespace(ctx, p.TeamID); err != nil {
				return err
			}
		}
		if err := c.prune(ctx, p, name); err != nil {
			return err
		}
		j, err := c.job(p, name, spec)
		if err != nil {
			return err
		}
		if err := c.Client.Create(ctx, j); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		return nil
	case err != nil:
		return err
	}
	_, ended := jobOutcome(&job)
	if !ended {
		start := *p.CheckRequestedAt
		if job.CreationTimestamp.After(start) {
			start = job.CreationTimestamp.Time
		}
		if c.now().Before(start.Add(c.timeout() + dbCheckSlack)) {
			return nil
		}
		if err := c.finish(ctx, p, false, "the test pod did not finish in time (is the team namespace out of quota?)"); err != nil {
			return err
		}
		return c.delete(ctx, &job)
	}
	res, err := c.result(ctx, &job)
	if err != nil {
		return err
	}
	if err := c.finish(ctx, p, res.OK, res.Message); err != nil {
		return err
	}
	return c.delete(ctx, &job)
}

// result reads the test pod's termination message.
func (c *DBChecker) result(ctx context.Context, job *batchv1.Job) (extdb.Result, error) {
	var pods corev1.PodList
	if err := c.Reader.List(ctx, &pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{"batch.kubernetes.io/job-name": job.Name}); err != nil {
		return extdb.Result{}, err
	}
	for _, pod := range pods.Items {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != DBCheckContainer || cs.State.Terminated == nil {
				continue
			}
			var r extdb.Result
			if json.Unmarshal([]byte(strings.TrimSpace(cs.State.Terminated.Message)), &r) == nil && r.Message != "" {
				return r, nil
			}
		}
	}
	if status, _ := jobOutcome(job); status == PreTimedOut {
		return extdb.Result{Message: "the test timed out"}, nil
	}
	return extdb.Result{Message: "the test pod reported no result"}, nil
}

func (c *DBChecker) delete(ctx context.Context, job *batchv1.Job) error {
	bg := metav1.DeletePropagationBackground
	return client.IgnoreNotFound(c.Client.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &bg}))
}

// prune deletes the connection's Jobs of older requests.
func (c *DBChecker) prune(ctx context.Context, p db.PendingCheck, keep string) error {
	var jobs batchv1.JobList
	if err := c.Reader.List(ctx, &jobs, client.InNamespace(p.Namespace),
		client.MatchingLabels{LabelComponent: ComponentDBCheck, LabelDBConnection: p.ID}); err != nil {
		return err
	}
	for i := range jobs.Items {
		if jobs.Items[i].Name != keep {
			if err := c.delete(ctx, &jobs.Items[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// job renders the test Job: one pod, no retry, restricted, no service
// account token, a deadline, removed by the TTL controller if the
// operator does not delete it first.
func (c *DBChecker) job(p db.PendingCheck, name string, spec extdb.Spec) (*batchv1.Job, error) {
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	l := labels(p.TeamID, "", "", "")
	l[LabelComponent] = ComponentDBCheck
	l[LabelDBConnection] = p.ID
	sc := workload.RestrictedContainer()
	sc.ReadOnlyRootFilesystem = ptr(true)
	deadline := int64(c.timeout() / time.Second)
	env := []corev1.EnvVar{{Name: EnvDBCheckSpec, Value: string(b)}, workload.HomeEnv}
	if len(c.DenyCIDRs) > 0 {
		env = append(env, corev1.EnvVar{Name: EnvDBCheckDenyCIDRs, Value: strings.Join(c.DenyCIDRs, ",")})
	}
	mem := *resource.NewQuantity(64<<20, resource.BinarySI)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: name, Labels: l},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			ActiveDeadlineSeconds:   ptr(deadline),
			TTLSecondsAfterFinished: ptr(int32(600)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue,
					v1alpha1.LabelTeam: p.TeamID, LabelComponent: ComponentDBCheck, LabelDBConnection: p.ID}},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{
						Name:  DBCheckContainer,
						Image: c.Image,
						Args:  []string{"dbcheck"},
						Env:   env,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: mem},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: mem},
						},
						SecurityContext:          sc,
						TerminationMessagePath:   corev1.TerminationMessagePathDefault,
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
					}},
					SecurityContext:               workload.RestrictedPod(),
					AutomountServiceAccountToken:  ptr(false),
					EnableServiceLinks:            ptr(false),
					TerminationGracePeriodSeconds: ptr(int64(5)),
				},
			},
		},
	}, nil
}
