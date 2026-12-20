// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package scheduler is ployd-build's queue consumer. Builds are Postgres
// rows (no Build CRD). Each tick it cancels builds a newer push to the same
// branch superseded, adopts running builds whose replica died, and claims
// queued builds (FOR UPDATE SKIP LOCKED; production, then pull requests,
// then branches) up to its concurrency. For each claimed build it fetches
// the source, resolves the plan and the build key, reuses an existing
// release when the key matches, and otherwise runs one pod per build
// (retried once on another node when the builder is lost), follows its
// log, and on success publishes the release in one transaction.
package scheduler

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"helm.sh/helm/v3/pkg/chart"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/thebluefowl/ployd/internal/build"
	"github.com/thebluefowl/ployd/internal/build/logs"
	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/build/pods"
	"github.com/thebluefowl/ployd/internal/build/render"
	"github.com/thebluefowl/ployd/internal/build/source"
	"github.com/thebluefowl/ployd/internal/build/turbocache"
	"github.com/thebluefowl/ployd/internal/bundle"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/internal/previews"
	"github.com/thebluefowl/ployd/internal/teamquota"
	"github.com/thebluefowl/ployd/internal/usage"
)

// MaxAttempts is how many pods a build may use: the first and one retry on
// another node when the builder is lost.
const MaxAttempts = 2

// Config tunes the scheduler.
type Config struct {
	// Owner names this replica in claimed_by: the host:port its log
	// endpoint answers on, so another replica can proxy a live log.
	Owner string
	// Images maps a Node.js major line to the builder image.
	Images map[string]string
	// BaseImageDigest is the builder image's digest, for the build key;
	// empty uses the image reference.
	BaseImageDigest string
	// BuilderVersion is ployd-build's version, for the build key.
	BuilderVersion string
	CPU            string
	CPULimit       string
	// DefaultMemoryMiB is used when a project has no build memory setting.
	DefaultMemoryMiB int
	Timeout          time.Duration
	// StartTimeout is how long a build pod may stay Pending (not scheduled,
	// image or volume not ready), and how long its state may be unreadable,
	// before the build fails; default 10 minutes.
	StartTimeout time.Duration
	// MaxConcurrent is the most builds running at once across all replicas.
	MaxConcurrent int
	PollInterval  time.Duration
	// StaleAfter is how long a running build may go without a heartbeat
	// before another replica adopts it.
	StaleAfter time.Duration
	S3         pods.S3
	// Registry is where server images are pushed, host[:port][/prefix]
	// (ployd-registry.ployd-system:5000); images are
	// <Registry>/<team-slug>/<project-slug>. Empty refuses server builds.
	Registry string
	// RegistryInsecure pushes over plain HTTP (the bundled dev registry).
	RegistryInsecure bool
	// RegistryAuthSecret is a dockerconfigjson Secret in the builds
	// namespace with push credentials (an external registry).
	RegistryAuthSecret string
	// TurboURL and TurboKey turn on the Turborepo remote cache for builds
	// (internal/build/turbocache): TurboURL is where build pods reach it,
	// TurboKey the install key its team tokens derive from. Either empty
	// leaves it off.
	TurboURL string
	TurboKey []byte
	// ImageRegistries is the platform admin's allowlist of registries (host,
	// or host/path prefix) an image project may deploy from (WP-29); empty
	// refuses image projects.
	ImageRegistries []string
	// ChartRegistries is the platform admin's allowlist of OCI registries
	// (host, or host/path prefix) a helm project may pull a chart from
	// (WP-29); empty refuses chart references, not charts in the repo.
	ChartRegistries []string
	// PullChart fetches an oci:// chart (default render.PullOCI).
	PullChart func(ctx context.Context, ref plan.ChartRef, version string) (*chart.Chart, error)
	// ResolveImage turns a tag into its digest (default ResolveDigest).
	ResolveImage func(context.Context, plan.ImageRef) (string, error)
}

func (c Config) withDefaults() Config {
	if c.Images == nil {
		c.Images = map[string]string{}
	}
	if c.ResolveImage == nil {
		c.ResolveImage = ResolveDigest
	}
	if c.CPU == "" {
		c.CPU = "1"
	}
	if c.DefaultMemoryMiB == 0 {
		c.DefaultMemoryMiB = 4096
	}
	if c.Timeout == 0 {
		c.Timeout = 30 * time.Minute
	}
	if c.StartTimeout == 0 {
		c.StartTimeout = 10 * time.Minute
	}
	if c.MaxConcurrent == 0 {
		c.MaxConcurrent = 4
	}
	if c.PollInterval == 0 {
		c.PollInterval = 2 * time.Second
	}
	if c.StaleAfter == 0 {
		c.StaleAfter = time.Minute
	}
	return c
}

// Scheduler consumes the build queue.
type Scheduler struct {
	Store   *db.Store
	Runner  pods.Runner
	Tokens  source.TokenMinter
	Source  source.Fetcher
	Objects objstore.Store // logs and manifest checks; may be nil
	Hub     *logs.Hub
	Log     *slog.Logger

	cfg     Config
	mu      sync.Mutex
	running map[string]context.CancelFunc
	wg      sync.WaitGroup
}

// New returns a scheduler.
func New(store *db.Store, runner pods.Runner, tokens source.TokenMinter, src source.Fetcher, objects objstore.Store, cfg Config) *Scheduler {
	return &Scheduler{Store: store, Runner: runner, Tokens: tokens, Source: src, Objects: objects, Hub: logs.NewHub(),
		Log: slog.Default(), cfg: cfg.withDefaults(), running: map[string]context.CancelFunc{}}
}

// Config returns the effective configuration.
func (s *Scheduler) Config() Config { return s.cfg }

// Run ticks until ctx ends, then waits for running builds to stop (their
// pods keep running; another replica adopts them).
func (s *Scheduler) Run(ctx context.Context) error {
	t := time.NewTicker(s.cfg.PollInterval)
	defer t.Stop()
	hb := time.NewTicker(s.cfg.StaleAfter / 4)
	defer hb.Stop()
	for {
		if _, err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("build queue tick", "err", err)
		}
		select {
		case <-ctx.Done():
			s.Wait()
			return nil
		case <-hb.C:
			s.heartbeat(ctx)
		case <-t.C:
		}
	}
}

// Wait blocks until every build goroutine has returned.
func (s *Scheduler) Wait() { s.wg.Wait() }

// Running lists the builds this replica runs.
func (s *Scheduler) Running() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.running))
	for id := range s.running {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (s *Scheduler) heartbeat(ctx context.Context) {
	if ids := s.Running(); len(ids) > 0 {
		if err := s.Store.Builds.Heartbeat(ctx, s.cfg.Owner, ids); err != nil {
			s.Log.Warn("build heartbeat", "err", err)
		}
	}
}

// Tick runs one pass over the queue and returns how many builds it started.
func (s *Scheduler) Tick(ctx context.Context) (int, error) {
	if err := s.supersede(ctx); err != nil {
		return 0, err
	}
	adopted, err := s.Store.Builds.AdoptStale(ctx, s.cfg.Owner, time.Now().Add(-s.cfg.StaleAfter))
	if err != nil {
		return 0, err
	}
	started := 0
	for _, j := range adopted {
		if s.isRunning(j.ID) {
			continue
		}
		s.start(ctx, j, true)
		started++
	}
	for len(s.Running()) < s.cfg.MaxConcurrent {
		j, err := s.claim(ctx)
		if errors.Is(err, db.ErrNotFound) {
			break
		}
		if err != nil {
			return started, err
		}
		s.start(ctx, j, false)
		started++
	}
	if err := s.gate(ctx); err != nil {
		return started, err
	}
	return started, nil
}

func (s *Scheduler) isRunning(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.running[id]
	return ok
}

// supersede cancels builds a newer push to the same branch replaced, emits
// build.failed (reason superseded) for each, and stops the local ones.
func (s *Scheduler) supersede(ctx context.Context) error {
	var gone []db.BuildJob
	err := s.Store.WithTx(ctx, func(r *db.Repos) error {
		var err error
		if gone, err = r.Builds.CancelSuperseded(ctx); err != nil {
			return err
		}
		for _, j := range gone {
			p, err := r.Projects.Get(ctx, j.ProjectID)
			if err != nil {
				return err
			}
			if err := insertEvent(ctx, r, "build.failed", p, j.EnvironmentID, map[string]any{
				"buildId": j.ID, "commitSha": j.CommitSHA, "reason": "superseded",
				"message": "a newer push to " + j.Branch + " replaced this build"}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, j := range gone {
		s.mu.Lock()
		cancel := s.running[j.ID]
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	return nil
}

// claim takes the next build and emits build.started in the same
// transaction.
func (s *Scheduler) claim(ctx context.Context) (db.BuildJob, error) {
	var job db.BuildJob
	err := s.Store.WithTx(ctx, func(r *db.Repos) error {
		// One claimer at a time across replicas, so the running count
		// below is the count when this build starts.
		if _, err := r.DB().Exec(ctx, `SELECT pg_advisory_xact_lock(7001)`); err != nil {
			return err
		}
		var running int
		if err := r.DB().QueryRow(ctx, `SELECT count(*) FROM builds WHERE status = 'running'`).Scan(&running); err != nil {
			return err
		}
		if running >= s.cfg.MaxConcurrent {
			return db.ErrNotFound
		}
		_, blocked, err := s.evaluate(ctx, r)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(blocked))
		for id := range blocked {
			ids = append(ids, id)
		}
		job, err = r.Builds.ClaimNext(ctx, s.cfg.Owner, db.NewID(db.PrefixRelease), ids)
		if err != nil {
			return err
		}
		p, err := r.Projects.Get(ctx, job.ProjectID)
		if err != nil {
			return err
		}
		data := map[string]any{"buildId": job.ID, "commitSha": job.CommitSHA, "branch": job.Branch, "trigger": job.Trigger}
		if job.PRNumber != nil {
			data["pullRequest"] = *job.PRNumber
		}
		return insertEvent(ctx, r, "build.started", p, nil, data)
	})
	return job, err
}

func (s *Scheduler) start(parent context.Context, j db.BuildJob, adopted bool) {
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	s.running[j.ID] = cancel
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, j.ID)
			s.mu.Unlock()
			cancel()
		}()
		s.execute(ctx, j, adopted)
	}()
}

// prepared is a build ready to run.
type prepared struct {
	project    db.Project
	env        *db.Environment
	plan       plan.Plan
	planJSON   []byte
	buildEnv   map[string]string
	envHash    string
	key        string
	image      string
	token      source.Token
	sourceURL  string
	reusable   *db.Release
	production bool
	// imageRepo is <registry>/<team>/<project> for server builds.
	imageRepo string
	// bundleKey and bundleDigest are a manifests or helm project's rendered
	// bundle, already in object storage.
	bundleKey, bundleDigest string
	// imageRef is an image project's <repo>@sha256:..., resolved and
	// checked against the allowlist before anything else runs.
	imageRef string
}

// failure is a build that ends as failed with an events.schema.json reason.
type failure struct {
	reason  string
	message string
}

func (f *failure) Error() string { return f.reason + ": " + f.message }

func fail(reason, format string, a ...any) error {
	return &failure{reason: reason, message: fmt.Sprintf(format, a...)}
}

func (s *Scheduler) execute(ctx context.Context, j db.BuildJob, adopted bool) {
	buf := s.Hub.Open(j.ID, nil)
	say := func(format string, a ...any) { _, _ = fmt.Fprintf(buf, "==> "+format+"\n", a...) }
	if adopted {
		say("Build adopted by %s", s.cfg.Owner)
	} else {
		say("Build %s of %s (%s) started", j.ID, j.CommitSHA[:12], j.Branch)
	}
	started := time.Now()
	if j.StartedAt != nil {
		started = *j.StartedAt
	}

	prep, err := s.prepare(ctx, j, buf)
	if err == nil && prep.reusable != nil {
		say("Build key %s matches release %s: reusing it, no build needed", prep.key, prep.reusable.ID)
		err = s.finishReused(ctx, j, prep, started)
	} else if err == nil && prep.imageRef != "" {
		say("Image %s: nothing to build", prep.imageRef)
		_, d, _ := strings.Cut(prep.imageRef, "@")
		err = s.publish(ctx, j, prep, started, "", *j.ReleaseID, nil, &serverImage{ref: prep.imageRef, digest: d})
	} else if err == nil && prep.bundleKey != "" {
		say("Bundle %s: nothing to build", prep.bundleDigest)
		err = s.publish(ctx, j, prep, started, "", *j.ReleaseID, nil, nil)
	} else if err == nil {
		var st pods.State
		st, err = s.runPods(ctx, j, prep, buf)
		if err == nil {
			err = s.finishSucceeded(ctx, j, prep, started, st)
		}
	}
	bg := context.WithoutCancel(ctx)
	var f *failure
	if err != nil && !errors.As(err, &f) && !errors.Is(err, errStopped) && ctx.Err() != nil {
		if !s.stopped(bg, j.ID) {
			// Shutting down: leave the build (and its pod) to the replica
			// that adopts it.
			buf.Close()
			s.Hub.Drop(j.ID)
			return
		}
		err = errStopped
	}
	switch {
	case err == nil:
		say("Build succeeded in %s", time.Since(started).Round(100*time.Millisecond))
	case errors.Is(err, errStopped):
		_ = s.Runner.Delete(bg, j.ID)
		s.endStopped(bg, j, started, buf)
	default:
		if f == nil {
			f = &failure{reason: pods.ReasonError, message: err.Error()}
		}
		f.message = buf.Redact(f.message)
		say("Build failed: %s", f.message)
		s.finishFailed(bg, j, f, started)
	}
	s.closeLog(bg, j.ID, buf)
}

var errStopped = errors.New("build stopped")

// prepare resolves everything before the pod: environment, source, plan,
// build env, image and build key.
func (s *Scheduler) prepare(ctx context.Context, j db.BuildJob, buf *logs.Buffer) (*prepared, error) {
	p := &prepared{}
	var err error
	if p.project, err = s.Store.Projects.Get(ctx, j.ProjectID); err != nil {
		return nil, err
	}
	p.production = j.PRNumber == nil && j.Branch == p.project.ProductionBranch
	if e, err := s.Store.Environments.FindEnvironmentForBuild(ctx, j.ProjectID, j.Branch, j.PRNumber, p.production); err == nil {
		p.env = &e
	} else if !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}

	repo := source.Repo{Owner: p.project.RepoOwner, Name: p.project.RepoName, InstallationID: p.project.RepoInstallationID}
	if p.token, err = s.Tokens.Token(ctx, repo); err != nil {
		return nil, err
	}
	p.sourceURL = s.Source.URL(repo, j.CommitSHA)
	rc, err := s.Source.Fetch(ctx, repo, j.CommitSHA, p.token)
	if err != nil {
		return nil, err
	}
	snap, err := source.ReadSnapshot(rc)
	_ = rc.Close()
	if err != nil {
		return nil, fail(pods.ReasonError, "reading the source: %v", err)
	}
	if p.plan, err = plan.Resolve(snap, plan.Project{Root: p.project.RootDirectory, Framework: deref(p.project.Framework),
		NodeVersion: deref(p.project.NodeVersion)}); err != nil {
		return nil, fail(pods.ReasonError, "%v", err)
	}
	switch {
	case p.plan.Workload == plan.WorkloadSPA:
	case p.plan.Image != nil:
		// An image project, or a stateful one from an [image].
		if err := s.resolveImage(ctx, p); err != nil {
			return nil, err
		}
	case p.plan.Workload == plan.WorkloadManifests || p.plan.Workload == plan.WorkloadHelm:
		if err := s.renderBundle(ctx, p, snap, j, buf); err != nil {
			return nil, err
		}
	case plan.IsServerImage(p.plan.Workload):
		if s.cfg.Registry == "" {
			return nil, fail(pods.ReasonError, "%s is a server app and this install has no image registry (values registry)", p.plan.Framework)
		}
		team, err := s.Store.Teams.Get(ctx, p.project.TeamID)
		if err != nil {
			return nil, err
		}
		p.imageRepo = ImageRepo(s.cfg.Registry, team.Slug, p.project.Slug)
	default:
		return nil, fail(pods.ReasonError, "workload %q is not supported", p.plan.Workload)
	}

	if err := s.resolveSidecars(ctx, p); err != nil {
		return nil, err
	}

	// Fork builds never get the project's env (build-time secrets or
	// runtime-public values).
	public := map[string]string{}
	p.buildEnv = map[string]string{}
	if !j.FromFork {
		if p.buildEnv, public, err = s.envFor(ctx, p.project, p.production, j); err != nil {
			return nil, err
		}
	}
	if p.project.RuntimePublicEnv && !j.FromFork {
		p.plan.Sync["publicEnv"] = public
	}
	turbo := map[string]string{}
	if s.cfg.TurboURL != "" && len(s.cfg.TurboKey) > 0 && !j.FromFork {
		tok := turbocache.Token(s.cfg.TurboKey, p.project.TeamID)
		turbo = map[string]string{"TURBO_API": s.cfg.TurboURL, "TURBO_TOKEN": tok, "TURBO_TEAM": p.project.TeamID}
	}
	buf.SetRedactor(logs.NewRedactor(append(values(p.buildEnv), p.token.Value, s.cfg.S3.SecretKey, turbo["TURBO_TOKEN"])...))
	p.envHash = envHash(p.buildEnv, public)
	// After the env hash: the cache settings are not a build input, and a
	// project's own TURBO_* variables win.
	for k, v := range turbo {
		if _, ok := p.buildEnv[k]; !ok {
			p.buildEnv[k] = v
		}
	}
	if p.planJSON, err = json.Marshal(p.plan); err != nil {
		return nil, err
	}

	var ok bool
	if p.image, ok = s.cfg.Images[p.plan.Node]; !ok && plan.IsServerImage(p.plan.Workload) {
		// A server image's Node.js comes from its base image (Railpack's
		// or image.NodeBaseImage), not from the builder pod's: any
		// builder will do (WP-15).
		if p.image, ok = s.cfg.Images[plan.DefaultNode]; !ok {
			if ks := keys(s.cfg.Images); len(ks) > 0 {
				p.image, ok = s.cfg.Images[ks[0]], true
			}
		}
	}
	if !ok && p.plan.Image == nil && p.bundleKey == "" {
		return nil, fail(pods.ReasonError, "Node.js %s is not available in the builder (available: %s)",
			p.plan.Node, strings.Join(keys(s.cfg.Images), ", "))
	}
	tree, dirs := snap.TreeHash(p.plan.Root, p.plan.Watch...)
	digest := s.cfg.BaseImageDigest
	if digest == "" {
		digest = p.image
	}
	if p.key, err = build.Key(build.KeyInputs{Tree: tree, Config: p.plan, BuildEnv: p.buildEnv, NodeVersion: p.plan.Node,
		BuilderVersion: s.cfg.BuilderVersion, BaseImageDigest: digest}); err != nil {
		return nil, err
	}
	var envID *string
	if p.env != nil {
		envID = &p.env.ID
	}
	if err := s.Store.Builds.SetPlan(ctx, j.ID, p.key, envID); err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintf(buf, "==> %s app in %s (%s), build key %s over %s\n", p.plan.Framework, p.plan.Root,
		p.plan.PackageManager, p.key, strings.Join(dirs, ", "))
	if rel, err := s.Store.Builds.FindReusable(ctx, j.ProjectID, p.key, j.ID); err == nil {
		p.reusable = &rel
	} else if !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	return p, nil
}

// envFor returns the build-time env and the runtime-public env that apply
// to the build: production scope for production, otherwise preview scope
// overridden by branch:<branch>.
func (s *Scheduler) envFor(ctx context.Context, p db.Project, production bool, j db.BuildJob) (map[string]string, map[string]string, error) {
	build, public := map[string]string{}, map[string]string{}
	list, err := s.Store.EnvVars.ListByProject(ctx, p.ID)
	if err != nil || len(list) == 0 {
		return build, public, err
	}
	vars, err := s.Store.EnvVars.ListWithValues(ctx, p.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("reading env vars: %w", err)
	}
	scopes := []string{"preview", "branch:" + j.Branch}
	if production {
		scopes = []string{"production"}
	}
	for _, scope := range scopes {
		for _, v := range vars {
			if v.Scope != scope {
				continue
			}
			switch v.Kind {
			case "build":
				build[v.Key] = v.Value
			case "runtime_public":
				public[v.Key] = v.Value
			}
		}
	}
	return build, public, nil
}

func envHash(build, public map[string]string) string {
	h := sha256.New()
	for _, part := range []struct {
		kind string
		m    map[string]string
	}{{"build", build}, {"runtime_public", public}} {
		for _, k := range keys(part.m) {
			v := sha256.Sum256([]byte(part.m[k]))
			fmt.Fprintf(h, "%s\x00%s\x00%x\n", part.kind, k, v)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func values(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// runPods runs the build's pod, retrying once on another node when the
// builder is lost. errStopped means the build was cancelled or superseded.
func (s *Scheduler) runPods(ctx context.Context, j db.BuildJob, p *prepared, buf *logs.Buffer) (pods.State, error) {
	attempt := j.Attempts
	if attempt == 0 {
		attempt = 1
	}
	var avoid []string
	mem := p.project.BuildMemoryMiB
	if mem == 0 {
		mem = s.cfg.DefaultMemoryMiB
	}
	for {
		envID := ""
		if p.env != nil {
			envID = p.env.ID
		}
		spec := pods.Spec{
			BuildID: j.ID, ReleaseID: *j.ReleaseID, TeamID: p.project.TeamID, ProjectID: p.project.ID, EnvironmentID: envID,
			Attempt: attempt, Image: p.image, Plan: string(p.planJSON), SourceURL: p.sourceURL, Token: p.token.Value,
			BuildEnv: p.buildEnv, S3: s.cfg.S3, CPU: s.cfg.CPU, CPULimit: s.cfg.CPULimit, MemoryMiB: mem,
			Timeout: s.cfg.Timeout, AvoidNodes: avoid,
		}
		if p.imageRepo != "" {
			spec.ServerImage = &pods.ServerImage{Ref: p.imageRepo + ":" + *j.ReleaseID, Insecure: s.cfg.RegistryInsecure,
				AuthSecret: s.cfg.RegistryAuthSecret}
		}
		pod, err := s.Runner.Start(ctx, spec)
		if err != nil {
			if ctx.Err() != nil {
				return pods.State{}, ctx.Err()
			}
			return pods.State{}, fmt.Errorf("starting the build pod: %w", err)
		}
		if err := s.Store.Builds.SetPod(ctx, j.ID, pod, attempt); err != nil && !errors.Is(err, db.ErrNotFound) {
			return pods.State{}, err
		}
		st, err := s.watch(ctx, j, pod, buf)
		cleanup := context.WithoutCancel(ctx)
		if err != nil {
			if errors.Is(err, errStopped) {
				_ = s.Runner.Delete(cleanup, j.ID)
			}
			return pods.State{}, err
		}
		_ = s.Runner.Delete(cleanup, j.ID)
		switch st.Phase {
		case pods.Succeeded:
			return st, nil
		case pods.Lost:
			if attempt >= MaxAttempts {
				return st, fail(pods.ReasonLost, "%s (no retries left)", st.Message)
			}
			_, _ = fmt.Fprintf(buf, "==> Builder lost (%s); retrying on another node\n", st.Message)
			if st.Node != "" {
				avoid = append(avoid, st.Node)
			}
			attempt++
		default:
			msg := st.Message
			if msg == "" {
				msg = fmt.Sprintf("the build exited with code %d", st.ExitCode)
			}
			return st, fail(st.Reason, "%s", msg)
		}
	}
}

// watch follows the pod's log into buf and polls its state (and the build
// row, for cancellation) until the pod finishes.
func (s *Scheduler) watch(ctx context.Context, j db.BuildJob, pod string, buf *logs.Buffer) (pods.State, error) {
	logCtx, stopLogs := context.WithCancel(ctx)
	defer stopLogs()
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		s.followLogs(logCtx, pod, buf)
	}()
	t := time.NewTicker(s.cfg.PollInterval)
	defer t.Stop()
	node := ""
	notRunning := time.Now() // since when the pod is Pending or unreadable
	lastMsg := ""
	for {
		select {
		case <-ctx.Done():
			if s.stopped(context.WithoutCancel(ctx), j.ID) {
				return pods.State{}, errStopped
			}
			return pods.State{}, ctx.Err()
		case <-t.C:
		}
		if s.stopped(ctx, j.ID) {
			return pods.State{}, errStopped
		}
		st, err := s.Runner.State(ctx, pod)
		if err != nil {
			s.Log.Warn("build pod state", "build", j.ID, "pod", pod, "err", err)
			if time.Since(notRunning) > s.cfg.StartTimeout {
				return pods.State{Phase: pods.Failed, Reason: pods.ReasonError,
					Message: fmt.Sprintf("the build pod's state was unreadable for %s: %v", s.cfg.StartTimeout, err)}, nil
			}
			continue
		}
		if st.Phase == pods.Pending {
			if st.Message != "" && st.Message != lastMsg {
				lastMsg = st.Message
				_, _ = fmt.Fprintf(buf, "==> Waiting for the build pod to start: %s\n", st.Message)
			}
			if time.Since(notRunning) > s.cfg.StartTimeout {
				msg := fmt.Sprintf("the build pod did not start within %s", s.cfg.StartTimeout)
				if st.Message != "" {
					msg += ": " + st.Message
				}
				return pods.State{Phase: pods.Failed, Reason: pods.ReasonTimedOut, Node: st.Node, Message: msg}, nil
			}
		} else {
			notRunning = time.Now()
		}
		if st.Node != "" && st.Node != node {
			node = st.Node
			_ = s.Store.Builds.SetNode(ctx, j.ID, node)
		}
		switch st.Phase {
		case pods.Succeeded, pods.Failed, pods.Lost:
			select {
			case <-logDone:
			case <-time.After(15 * time.Second):
			}
			stopLogs()
			<-logDone
			return st, nil
		}
	}
}

// stopped reports whether the build row says it should no longer run
// (cancelled through the API, or superseded).
func (s *Scheduler) stopped(ctx context.Context, id string) bool {
	j, err := s.Store.Builds.GetJob(ctx, id)
	return err == nil && j.Status != "running"
}

// followLogs copies the pod's log into buf line by line (redaction works
// on whole lines). A dropped stream is reopened and the bytes already
// copied are skipped.
func (s *Scheduler) followLogs(ctx context.Context, pod string, buf *logs.Buffer) {
	var seen int64
	for ctx.Err() == nil {
		rc, err := s.Runner.Logs(ctx, pod, true)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		r := bufio.NewReaderSize(rc, 64<<10)
		skip := seen
		var line []byte // the current line, cut at maxLogLine
		var raw int64   // bytes the current line took in the stream
		cut := false
		for {
			chunk, err := r.ReadSlice('\n')
			raw += int64(len(chunk))
			if !cut {
				if room := maxLogLine - len(line); len(chunk) > room {
					line = append(line, chunk[:room]...)
					cut = true
				} else {
					line = append(line, chunk...)
				}
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if raw > 0 {
				data, adv := line, raw
				if cut {
					data = append(data, "\n[ployd] line cut at 1 MiB\n"...)
				}
				if skip > 0 {
					if skip >= raw {
						data, adv, skip = nil, 0, skip-raw
					} else {
						if !cut {
							data = data[skip:]
						}
						adv, skip = raw-skip, 0
					}
				}
				if len(data) > 0 {
					_, _ = buf.Write(data)
				}
				seen += adv
			}
			line, raw, cut = line[:0], 0, false
			if err != nil {
				break
			}
		}
		_ = rc.Close()
		st, err := s.Runner.State(ctx, pod)
		if err == nil && st.Phase != pods.Pending && st.Phase != pods.Running {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// maxLogLine caps one line of a build's log in the scheduler's memory: a
// build that prints without a newline would otherwise fill it.
const maxLogLine = 1 << 20

// ManifestKey is where ployd-sync writes a release's manifest.
func ManifestKey(releaseID string) string { return "manifests/" + releaseID + ".json" }

// LogKey is where a finished build's log is kept.
func LogKey(buildID string) string { return "logs/" + buildID + ".txt" }

// finishSucceeded publishes the release in ONE transaction: build
// succeeded with its manifest key, the release row, the environment's
// current release, outbox rows for the release and the environment, and
// build.succeeded.
func (s *Scheduler) finishSucceeded(ctx context.Context, j db.BuildJob, p *prepared, started time.Time, st pods.State) error {
	rel := *j.ReleaseID
	if p.imageRepo != "" {
		img, err := resultImage(p.imageRepo, st.Result)
		if err != nil {
			return err
		}
		if img.staticKey != "" {
			img.staticKey = ManifestKey(rel)
			if s.Objects != nil {
				ok, err := s.Objects.Exists(ctx, img.staticKey)
				if err != nil {
					return err
				}
				if !ok {
					return fail(pods.ReasonError, "the build finished but %s was not written", img.staticKey)
				}
			}
		}
		return s.publish(ctx, j, p, started, "", rel, nil, img)
	}
	mk := ManifestKey(rel)
	if s.Objects != nil {
		ok, err := s.Objects.Exists(ctx, mk)
		if err != nil {
			return err
		}
		if !ok {
			return fail(pods.ReasonError, "the build finished but %s was not written", mk)
		}
	}
	return s.publish(ctx, j, p, started, mk, rel, nil, nil)
}

// serverImage is a node-server release's image.
type serverImage struct {
	ref    string // <repo>@sha256:...
	digest string // sha256:...
	// staticKey is the manifest of the files ployd-edge serves for the
	// release (Next.js _next/static and public/), "" when none.
	staticKey string
	// staticPaths are public/'s files by URL path (resolved_config
	// "staticPaths": the operator routes them to ployd-edge).
	staticPaths []string
}

// ImageRepo is a project's image repository in the registry.
func ImageRepo(registry, team, project string) string {
	return strings.TrimSuffix(registry, "/") + "/" + strings.ToLower(team) + "/" + strings.ToLower(project)
}

// resultImage reads the pushed digest from the build pod's result.
func resultImage(repo, result string) (*serverImage, error) {
	var r struct {
		ImageDigest    string   `json:"imageDigest"`
		StaticManifest bool     `json:"staticManifest"`
		StaticPaths    []string `json:"staticPaths"`
	}
	if err := json.Unmarshal([]byte(result), &r); err != nil || !digestRE.MatchString(r.ImageDigest) {
		return nil, fail(pods.ReasonError, "the build finished but reported no image digest (%q)", truncate(result, 200))
	}
	img := &serverImage{ref: repo + "@" + r.ImageDigest, digest: r.ImageDigest}
	if r.StaticManifest {
		img.staticKey = "pending" // the release's manifest key, set by the caller
		for _, p := range r.StaticPaths {
			if staticPathRE.MatchString(p) && len(img.staticPaths) < maxStaticPaths {
				img.staticPaths = append(img.staticPaths, p)
			}
		}
	}
	return img, nil
}

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// staticPathRE is a path a Gateway API path match accepts; maxStaticPaths
// is the most a release routes to ployd-edge (agent.MaxStaticPaths).
var staticPathRE = regexp.MustCompile(`^/(?:[-A-Za-z0-9/._~!$&'()*+,;=:@]|%[0-9a-fA-F]{2})*$`)

const maxStaticPaths = 63

// finishReused ends a build whose key matched an earlier build. In the
// same environment the earlier release becomes current again; in another
// environment a new release is made from a copy of its manifest (the
// edge finds manifests by release id).
func (s *Scheduler) finishReused(ctx context.Context, j db.BuildJob, p *prepared, started time.Time) error {
	old := p.reusable
	var img *serverImage
	if p.bundleKey != "" {
		// A bundle is addressed by digest: the release only names it.
		if p.env == nil || old.EnvironmentID == p.env.ID {
			return s.publish(ctx, j, p, started, "", old.ID, &old.ID, nil)
		}
		return s.publish(ctx, j, p, started, "", *j.ReleaseID, &old.ID, nil)
	}
	if plan.IsServerImage(old.Workload) || old.Workload == plan.WorkloadImage {
		if old.ImageRef == nil {
			return fmt.Errorf("release %s has no image to reuse", old.ID)
		}
		_, d, _ := strings.Cut(*old.ImageRef, "@")
		img = &serverImage{ref: *old.ImageRef, digest: d}
		// The static assets stay where the earlier build put them: a
		// manifest is found by its key, whatever release it is named for.
		if old.StaticManifestKey != nil {
			img.staticKey = *old.StaticManifestKey
			if sp, ok := old.ResolvedConfig["staticPaths"].([]any); ok {
				for _, v := range sp {
					if p, ok := v.(string); ok {
						img.staticPaths = append(img.staticPaths, p)
					}
				}
			}
		}
	}
	if p.env == nil || old.EnvironmentID == p.env.ID {
		mk := ManifestKey(old.ID)
		if img != nil {
			mk = ""
		}
		return s.publish(ctx, j, p, started, mk, old.ID, &old.ID, img)
	}
	if img != nil {
		// An image is addressed by digest: a new release just names it.
		return s.publish(ctx, j, p, started, "", *j.ReleaseID, &old.ID, img)
	}
	if s.Objects == nil {
		return errors.New("reusing a release in another environment needs object storage")
	}
	rel := *j.ReleaseID
	b, err := s.Objects.Get(ctx, ManifestKey(old.ID))
	if err != nil {
		return fmt.Errorf("reading manifest of %s: %w", old.ID, err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("manifest of %s: %w", old.ID, err)
	}
	m["releaseId"] = rel
	m["createdAt"] = time.Now().UTC().Format(time.RFC3339)
	nb, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := s.Objects.Put(ctx, ManifestKey(rel), nb, "application/json"); err != nil {
		return err
	}
	return s.publish(ctx, j, p, started, ManifestKey(rel), rel, &old.ID, nil)
}

// publish is the success transaction. current is the release the
// environment points at afterwards; reused is set when no pod ran.
func (s *Scheduler) publish(ctx context.Context, j db.BuildJob, p *prepared, started time.Time, manifestKey, current string,
	reused *string, img *serverImage) error {
	// A production release with ployd.toml HTTP jobs needs the
	// project's CRON_SECRET in the env the operator renders for its first
	// rollout: make it before the release exists, not when the jobs are
	// imported after build.succeeded (that would roll the pods a second
	// time and leave the first ones without it).
	if p.env != nil && p.env.Kind == "production" && hasHTTPJobs(p.plan.Jobs) {
		if _, _, err := jobs.CronSecret(ctx, s.Store, j.ProjectID); err != nil {
			return fmt.Errorf("CRON_SECRET for the HTTP jobs: %w", err)
		}
	}
	err := s.Store.WithTx(ctx, func(r *db.Repos) error {
		if _, err := r.Builds.MarkSucceeded(ctx, j.ID, time.Now(), manifestKey, reused); err != nil {
			return err
		}
		if img != nil {
			if err := r.Builds.SetImageDigest(ctx, j.ID, img.digest); err != nil {
				return err
			}
		}
		var envID *string
		if p.env != nil {
			envID = &p.env.ID
			sameEnvReuse := reused != nil && current == *reused
			if !sameEnvReuse {
				var cfg map[string]any
				if err := json.Unmarshal(p.planJSON, &cfg); err != nil {
					return err
				}
				cfg["buildKey"] = p.key
				source := "deploy"
				if j.PromotedFrom != nil {
					source = "promote"
				}
				rel := db.Release{ID: current, EnvironmentID: p.env.ID, BuildID: &j.ID,
					Source: source, Workload: plan.WorkloadSPA, ResolvedConfig: cfg, EnvSnapshotHash: &p.envHash,
					CreatedBy: j.TriggeredBy}
				if p.plan.Framework != "" {
					fw := p.plan.Framework
					rel.Framework = &fw
				}
				if img != nil {
					rel.Workload = p.plan.Workload
					rel.ImageRef = &img.ref
					cfg["imageRef"] = img.ref
					if sv := p.plan.Server; sv != nil {
						rel.Port = sv.Port
						if sv.HealthPath != "" {
							rel.HealthPath = &sv.HealthPath
						}
						if sv.RouteTimeoutSeconds > 0 {
							t := sv.RouteTimeoutSeconds
							rel.RouteTimeoutSeconds = &t
						}
					}
					if img.staticKey != "" {
						k := img.staticKey
						rel.StaticManifestKey = &k
						cfg["staticManifestKey"] = k
						cfg["staticPaths"] = img.staticPaths
					}
				} else if p.bundleKey != "" {
					rel.Workload = p.plan.Workload
					cfg["bundleKey"], cfg["bundleDigest"] = p.bundleKey, p.bundleDigest
				} else {
					cfg["manifestKey"] = manifestKey
				}
				if _, err := r.Releases.Create(ctx, rel); err != nil {
					return err
				}
			}
			if err := r.Environments.SetCurrentRelease(ctx, p.env.ID, current); err != nil {
				return err
			}
			if _, err := r.Outbox.Enqueue(ctx, "release", current); err != nil {
				return err
			}
			if _, err := r.Outbox.Enqueue(ctx, "environment", p.env.ID); err != nil {
				return err
			}
			if p.env.Kind == "preview" {
				// The preview cap (WP-12): an awake server-app preview
				// beyond it makes room or starts asleep.
				if err := previews.AdmitDeploy(ctx, r.DB(), p.env.ID, previews.SettingsFromDB(ctx, s.Store)); err != nil {
					return err
				}
			}
			if j.PromotedFrom != nil && p.env.Kind == "production" {
				if err := insertEvent(ctx, r, "release.promoted", p.project, envID, map[string]any{
					"releaseId": current, "fromReleaseId": *j.PromotedFrom, "rebuilt": true}); err != nil {
					return err
				}
			}
		}
		data := map[string]any{"buildId": j.ID, "commitSha": j.CommitSHA,
			"durationMs": max(0, time.Since(started).Milliseconds()), "reused": reused != nil}
		return insertEvent(ctx, r, "build.succeeded", p.project, envID, data)
	})
	if errors.Is(err, db.ErrNotFound) {
		return errStopped // cancelled while finishing: publish nothing
	}
	return err
}

// hasHTTPJobs says whether ployd.toml declares an HTTP job.
func hasHTTPJobs(js []plan.Job) bool {
	for _, j := range js {
		if j.Path != "" {
			return true
		}
	}
	return false
}

func (s *Scheduler) finishFailed(ctx context.Context, j db.BuildJob, f *failure, started time.Time) {
	err := s.Store.WithTx(ctx, func(r *db.Repos) error {
		cur, err := r.Builds.MarkFailed(ctx, j.ID, time.Now(), f.message)
		if err != nil {
			return err
		}
		p, err := r.Projects.Get(ctx, j.ProjectID)
		if err != nil {
			return err
		}
		return insertEvent(ctx, r, "build.failed", p, cur.EnvironmentID, map[string]any{
			"buildId": j.ID, "commitSha": j.CommitSHA, "reason": f.reason, "message": truncate(f.message, 2000),
			"durationMs": max(0, time.Since(started).Milliseconds())})
	})
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		s.Log.Error("recording build failure", "build", j.ID, "err", err)
	}
}

// endStopped records a build cancelled while it ran. A superseded build's
// event was emitted when it was superseded; one cancelled through the API
// gets build.failed reason cancelled here.
func (s *Scheduler) endStopped(ctx context.Context, j db.BuildJob, started time.Time, buf *logs.Buffer) {
	cur, err := s.Store.Builds.GetJob(ctx, j.ID)
	if err != nil {
		return
	}
	if cur.FailureReason != nil && *cur.FailureReason == "superseded" {
		_, _ = fmt.Fprintf(buf, "==> Build superseded by a newer push to %s\n", j.Branch)
		return
	}
	_, _ = fmt.Fprintf(buf, "==> Build cancelled\n")
	if cur.Status != "cancelled" {
		return
	}
	err = s.Store.WithTx(ctx, func(r *db.Repos) error {
		p, err := r.Projects.Get(ctx, j.ProjectID)
		if err != nil {
			return err
		}
		return insertEvent(ctx, r, "build.failed", p, cur.EnvironmentID, map[string]any{
			"buildId": j.ID, "commitSha": j.CommitSHA, "reason": "cancelled",
			"durationMs": max(0, time.Since(started).Milliseconds())})
	})
	if err != nil {
		s.Log.Error("recording build cancel", "build", j.ID, "err", err)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// closeLog ends the live log and keeps it in object storage at
// logs/<build-id>.txt.
func (s *Scheduler) closeLog(ctx context.Context, id string, buf *logs.Buffer) {
	buf.Close()
	if s.Objects == nil {
		time.AfterFunc(10*time.Minute, func() { s.Hub.Drop(id) })
		return
	}
	if err := s.Objects.Put(ctx, LogKey(id), buf.Bytes(), "text/plain; charset=utf-8"); err != nil {
		s.Log.Error("saving build log", "build", id, "err", err)
		time.AfterFunc(10*time.Minute, func() { s.Hub.Drop(id) })
		return
	}
	s.Hub.Drop(id)
}

func insertEvent(ctx context.Context, r *db.Repos, typ string, p db.Project, envID *string, data map[string]any) error {
	_, err := r.Events.Insert(ctx, db.Event{Type: typ, TeamID: p.TeamID, ProjectID: &p.ID, EnvironmentID: envID,
		Actor: db.EventActor{Type: "system", Name: "ployd-build"}, Data: data})
	return err
}

// ReadLog returns a finished build's stored log.
func (s *Scheduler) ReadLog(ctx context.Context, id string) (io.Reader, error) {
	if s.Objects == nil {
		return nil, objstore.ErrNotFound
	}
	b, err := s.Objects.Get(ctx, LogKey(id))
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(b), nil
}

// resolveImage checks an image project's registry against the allowlist and
// pins its tag to a digest. The digest goes into the plan, so a moved tag is
// a new build key.
func (s *Scheduler) resolveImage(ctx context.Context, p *prepared) error {
	ref, err := plan.ParseImageRef(p.plan.Image.Ref)
	if err != nil {
		return fail(pods.ReasonError, "%v", err)
	}
	if !ref.Allowed(s.cfg.ImageRegistries) {
		return fail(pods.ReasonError, "image registry %s is not allowed on this install (ask a platform admin to add it to ployd.imageRegistries)", ref.Host)
	}
	if ref.Digest == "" {
		if ref.Digest, err = s.cfg.ResolveImage(ctx, ref); err != nil {
			return fail(pods.ReasonError, "%v", err)
		}
	}
	p.plan.Image.Digest = ref.Digest
	p.imageRef = ref.Repo() + "@" + ref.Digest
	return nil
}

// renderBundle renders a manifests or helm project into its bundle, checks
// it against the guardrails for the team's namespace and stores it by
// content. The digest goes into the plan, so a chart that changed under a
// version is a new build key.
func (s *Scheduler) renderBundle(ctx context.Context, p *prepared, snap *source.Snapshot, j db.BuildJob, buf *logs.Buffer) error {
	if s.Objects == nil {
		return fail(pods.ReasonError, "%s projects need object storage for the rendered bundle", p.plan.Workload)
	}
	if !p.production {
		return fail(pods.ReasonError, "%s projects deploy production only: their objects keep the names the repository gives them, so a preview would collide with production", p.plan.Workload)
	}
	team, err := s.Store.Teams.Get(ctx, p.project.TeamID)
	if err != nil {
		return err
	}
	var objs []*unstructured.Unstructured
	var expose *plan.Expose
	if m := p.plan.Manifests; m != nil {
		expose = m.Expose
		objs, err = render.Manifests(snap, p.plan.Root, *m)
	} else {
		h := p.plan.Helm
		expose = h.Expose
		var res render.Result
		res, err = render.Helm(ctx, snap, *h, render.HelmConfig{Namespace: team.Namespace, Name: p.project.Slug,
			ChartRegistries: s.cfg.ChartRegistries, Pull: s.cfg.PullChart})
		for _, w := range res.Warnings {
			_, _ = fmt.Fprintf(buf, "warning: %s\n", w)
		}
		objs = res.Objects
	}
	if err != nil {
		return fail(pods.ReasonError, "%v", err)
	}
	data, digest, err := render.Bundle(objs, team.Namespace, expose)
	if err != nil {
		return fail(pods.ReasonError, "%v", err)
	}
	p.bundleDigest, p.bundleKey = digest, bundle.Key(digest)
	if p.plan.Manifests != nil {
		p.plan.Manifests.Digest = digest
	} else {
		p.plan.Helm.Digest = digest
	}
	_, _ = fmt.Fprintf(buf, "==> %s: %d objects, bundle %s\n", p.plan.Workload, len(objs), digest)
	return s.Objects.Put(ctx, p.bundleKey, data, "application/yaml")
}

// resolveSidecars checks every sidecar's registry against the allowlist and
// pins its tag to a digest, like resolveImage; the pinned reference goes into
// the plan (and so the build key).
func (s *Scheduler) resolveSidecars(ctx context.Context, p *prepared) error {
	for i := range p.plan.Sidecars {
		sc := &p.plan.Sidecars[i]
		ref, err := plan.ParseImageRef(sc.Image)
		if err != nil {
			return fail(pods.ReasonError, "%v", err)
		}
		if !ref.Allowed(s.cfg.ImageRegistries) {
			return fail(pods.ReasonError, "sidecar %s: image registry %s is not allowed on this install (ask a platform admin to add it to ployd.imageRegistries)", sc.Name, ref.Host)
		}
		if ref.Digest == "" {
			if ref.Digest, err = s.cfg.ResolveImage(ctx, ref); err != nil {
				return fail(pods.ReasonError, "sidecar %s: %v", sc.Name, err)
			}
		}
		sc.Pinned = ref.Repo() + "@" + ref.Digest
	}
	return nil
}

// evaluate judges every team with an active build against its build limits
// (WP-22) and returns the team's usage and the reason each blocked team's
// queued builds wait.
func (s *Scheduler) evaluate(ctx context.Context, r *db.Repos) ([]db.TeamBuildUsage, map[string]string, error) {
	now := time.Now()
	start, end, _ := usage.Period(now)
	us, err := r.Builds.BuildUsage(ctx, start, "")
	if err != nil {
		return nil, nil, err
	}
	blocked := map[string]string{}
	for _, u := range us {
		if reason := usage.QueueReason(teamquota.FromMap(u.Quota), u.Seconds, u.Running, end); reason != "" {
			blocked[u.TeamID] = reason
		}
	}
	return us, blocked, nil
}

// gate records why queued builds wait (builds.queue_reason) and announces
// usage.warning once per threshold and month. It runs at the end of a tick;
// the claim itself re-evaluates the limits under its lock.
func (s *Scheduler) gate(ctx context.Context) error {
	return s.Store.WithTx(ctx, func(r *db.Repos) error {
		us, blocked, err := s.evaluate(ctx, r)
		if err != nil {
			return err
		}
		if err := r.Builds.SetQueueReasons(ctx, blocked); err != nil {
			return err
		}
		_, end, period := usage.Period(time.Now())
		for _, u := range us {
			q := teamquota.FromMap(u.Quota)
			if q.BuildMinutes <= 0 {
				continue
			}
			pct := usage.Percent(u.Seconds, float64(q.BuildMinutes)*60)
			for _, th := range []int{usage.WarnPercent, usage.FullPercent} {
				if pct < th {
					continue
				}
				first, err := r.UsageWarnings.Mark(ctx, u.TeamID, period, "build_minutes", th)
				if err != nil || !first {
					if err != nil {
						return err
					}
					continue
				}
				if _, err := r.Events.Insert(ctx, db.Event{Type: "usage.warning", TeamID: u.TeamID,
					Actor: db.EventActor{Type: "system", Name: "ployd-build"},
					Data: map[string]any{"metric": "build_minutes", "threshold": th, "used": int(u.Seconds / 60),
						"limit": q.BuildMinutes, "period": period, "resetsAt": end.Format(time.RFC3339)}}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
