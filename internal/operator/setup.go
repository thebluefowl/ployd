// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package operator is ployd-operator (WP-04, WP-08): it projects Postgres
// (the source of truth) into Ployd's CRs and turns them into a running SPA.
//
//   - The outbox reconciler (Outbox) claims rows the API and the builder
//     write in the same transaction as each change and applies them to
//     Project, Environment and Release CRs in the team namespace
//     ployd-t-<team-slug>, which it creates. A full resync runs at start and
//     every 10 minutes.
//   - The Project, Environment and Release controllers re-project their CR
//     on every event, so a CR edited (or deleted) by hand is put back to
//     match Postgres, unless it carries ployd.dev/paused.
//   - The Environment controller makes an SPA environment serve its release:
//     status (current release, manifest key, Ready), an HTTPRoute per
//     environment to the ployd-edge Service, the environment's state and
//     deployed release mirrored to Postgres and, once per pointer swap, a
//     deploy.succeeded event (which ployd-api's edge server turns into a
//     RouteUpdate). It also garbage-collects releases beyond the newest 20
//     per environment, keeping pinned ones and the one serving: the CR goes,
//     the Postgres row stays with pruned_at set.
//   - Server apps (node-server, WP-13) run through workload drivers
//     (internal/operator/workload): the Environment controller renders the
//     release with its driver (Deployment, Service, HTTPRoute straight to
//     the Service, HPA in production), materialises the runtime env from
//     Postgres into a per-Environment Secret, judges the rollout (a failed
//     one keeps the old pods serving and writes deploy.failed once) and
//     scales previews to zero and back (Environment.spec.asleep).
//   - Team namespaces (teamns.go, WP-18 d) are projected from the outbox
//     kind "team" and every team in Postgres: PodSecurity "restricted"
//     (enforced), a ResourceQuota and a LimitRange from the team's quota,
//     and default-deny NetworkPolicies; a deleted team's namespace goes.
//   - A release with a pre-deploy command (ployd.toml [deploy] pre, WP-30)
//     runs it once as a Job on its image before anything of it is rendered
//     (predeploy.go); a failure fails the deploy and the old release keeps
//     serving.
//   - Command jobs (commandjob.go, WP-19b) run on the production release's
//     image as Kubernetes Jobs: a CronJob (Forbid, time zone) per scheduled
//     Job CR, one Job per "run now" (outbox kind "job_run"); each Job is
//     recorded as a run in job_runs, with its output, job.run.finished and
//     alert.fired when the job starts failing.
//   - External databases (WP-23, dbcheck.go): each reachability test
//     ployd-api asks for runs as a short-lived Job in the team namespace;
//     linked connections join the runtime env (Store.RuntimeEnv).
//   - Alert rules (alertrules.go, WP-20 b): the outbox kind "alert_rules"
//     writes every enabled rule into the ConfigMap ployd-alert-rules, the
//     rule file of the bundled Prometheus, and asks it to reload.
//   - The PloydConfig controller owns the shared Gateway "ployd", its
//     HTTP-to-HTTPS redirect and the wildcard Certificate "ployd-wildcard".
package operator

import (
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// Scheme is the client-go kinds plus Ployd's. Gateway API and cert-manager
// objects are handled as unstructured.
func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(v1alpha1.AddToScheme(s))
	return s
}

// Config configures the operator.
type Config struct {
	Gateway GatewayConfig
	// KeepReleases per environment (default 20).
	KeepReleases int
	// Workloads configures server apps (WP-13).
	Workloads WorkloadConfig
	// PreDeploy configures the pre-deploy command (WP-30); PodLogs nil
	// reads pod logs from the manager's API server.
	PreDeploy PreDeployConfig
	// CommandJobs configures command jobs (WP-19b); PodLogs nil reads pod
	// logs from the manager's API server, Logs nil uses PreDeploy.Logs.
	CommandJobs CommandJobConfig
	// DBCheck configures external database reachability tests (WP-23).
	DBCheck DBCheckConfig
	// AlertRules is where alert rules are written (WP-20 b).
	AlertRules AlertRulesConfig
	// OutboxPoll and Resync: see Outbox.
	OutboxPoll time.Duration
	Resync     time.Duration
}

// DBCheckConfig configures the DBChecker.
type DBCheckConfig struct {
	// Image runs `dbcheck` (ployd-operator's own image); empty records
	// every test as not configured.
	Image string
	// DenyCIDRs are further ranges the test refuses.
	DenyCIDRs []string
	// Timeout bounds one test (default 60 s).
	Timeout time.Duration
}

// Setup adds the controllers and the outbox reconciler to mgr.
func Setup(mgr ctrl.Manager, store *Store, cfg Config) error {
	p := &Projector{Client: mgr.GetClient(), Store: store, Network: cfg.Workloads.Network, AlertRules: cfg.AlertRules}
	var cs kubernetes.Interface
	clientset := func() (kubernetes.Interface, error) {
		if cs != nil {
			return cs, nil
		}
		var err error
		cs, err = kubernetes.NewForConfig(mgr.GetConfig())
		return cs, err
	}
	if cfg.Workloads.Hooks.PreDeploy == nil {
		if cfg.PreDeploy.PodLogs == nil {
			cs, err := clientset()
			if err != nil {
				return err
			}
			cfg.PreDeploy.PodLogs = KubePodLogs{Client: cs}
		}
		pd := &PreDeployer{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Store: store, Config: cfg.PreDeploy}
		cfg.Workloads.Hooks.PreDeploy = pd.Run
	}
	cj := cfg.CommandJobs
	if cj.PodLogs == nil {
		cs, err := clientset()
		if err != nil {
			return err
		}
		cj.PodLogs = KubePodLogs{Client: cs, Container: JobContainer}
	}
	if cj.Logs == nil {
		cj.Logs = cfg.PreDeploy.Logs
	}
	commandJobs := &CommandJobs{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Store: store, Config: cj,
		FeaturesOf: cfg.Workloads.FeaturesOf, Projector: p}
	p.Runs = commandJobs.ApplyRun
	if err := setupControllers(mgr, store, p, cfg); err != nil {
		return err
	}
	if err := setupCommandJobs(mgr, commandJobs); err != nil {
		return err
	}
	if err := setupTeamNamespaces(mgr, store, p); err != nil {
		return err
	}
	if err := mgr.Add(&DBChecker{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Store: store,
		EnsureNamespace: p.ensureTeam, Image: cfg.DBCheck.Image, DenyCIDRs: cfg.DBCheck.DenyCIDRs,
		Timeout: cfg.DBCheck.Timeout}); err != nil {
		return err
	}
	return mgr.Add(&Outbox{Store: store, Projector: p, Log: mgr.GetLogger().WithName("outbox"),
		Poll: cfg.OutboxPoll, Resync: cfg.Resync})
}
