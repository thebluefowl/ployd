// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
)

// WP-29 on kind: the worker and image workload types deploy and roll back.
//
//   - worker (acme/worker-app): a Node process with no port, built like a
//     server. Two pods (ployd.toml [worker] replicas), no Service or route;
//     a second push replaces them, and a rollback runs the first release's
//     image again as a new release.
//   - image (acme/image-app): ployd.toml names a public nginx image pinned
//     by digest; there is no build pod. It serves through the Gateway, a
//     second push by tag deploys another digest, an image from a registry
//     outside ployd.imageRegistries is refused, and a rollback runs the
//     first digest again.
//
//   - manifests (acme/manifests-app) and helm (acme/helm-app): a Kustomize
//     directory and a chart in the repo, rendered at build time into a
//     bundle and applied to the team namespace. Each serves nginx through
//     the Gateway; a second push changes a generated ConfigMap's name, so
//     the old one is pruned; a rollback applies the first bundle again and
//     prunes the second's. A bundle with a Secret is refused at build, and
//     the chart's Helm hook never runs.
//
// Runs only with PLOYD_E2E_WORKLOADS=1 (CI job e2e-workloads): a server
// build and two image pulls from Docker Hub do not fit the main e2e job.

const (
	workerRepo = "acme/worker-app"
	workerSlug = "worker-app"
	imageRepo  = "acme/image-app"
	imageSlug  = "image-app"
	// nginxDigest is nginxinc/nginx-unprivileged:1.27-alpine, as pinned in
	// test/fixtures/image-app/ployd.toml.
	nginxDigest = "sha256:65e3e85dbaed8ba248841d9d58a899b6197106c23cb0ff1a132b7bfe0547e4c0"
	nginxImage  = "docker.io/nginxinc/nginx-unprivileged@" + nginxDigest
)

func workloadsE2E(t *testing.T) (*apiClient, *forward, string) {
	t.Helper()
	if env("PLOYD_E2E_WORKLOADS", "") != "1" {
		t.Skip("set PLOYD_E2E_WORKLOADS=1 to run (CI job e2e-workloads)")
	}
	installChart(t)
	api := e2eAPI(t)
	return api, portForward(t, namespace, "svc/ployd-fake-github", 80), firstTeam(t, api)
}

// productionState is the production environment's id, phase and current
// release (the CR name, rel-...).
func productionState(t *testing.T, ns, projectID string) (envID, phase, rel string) {
	t.Helper()
	out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "environments.ployd.dev", "-l", "ployd.dev/project="+projectID,
		"-o", `jsonpath={range .items[?(@.spec.kind=="production")]}{.spec.id}/{.status.phase}/{.status.currentRelease}{end}`)
	parts := strings.SplitN(strings.TrimSpace(out), "/", 3)
	if len(parts) != 3 {
		return "", "", ""
	}
	return parts[0], parts[1], parts[2]
}

// runningRelease waits for the production environment to run a release
// other than not, and returns its id and the release id (rel_...).
func runningRelease(t *testing.T, ns, projectID, what, not string) (envID, crName, relID string) {
	t.Helper()
	waitFor(t, serveTimeout, what, func() error {
		var phase string
		envID, phase, crName = productionState(t, ns, projectID)
		if phase != "Running" || crName == "" || crName == not {
			return fmt.Errorf("phase %q release %q", phase, crName)
		}
		return nil
	})
	return envID, crName, strings.Replace(crName, "-", "_", 1)
}

func rollbackTo(t *testing.T, api *apiClient, envID, relID string) {
	t.Helper()
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/environments/"+envID+"/rollback", map[string]any{"releaseId": relID}, nil)
}

func podsOf(t *testing.T, ns, relID string) []string {
	t.Helper()
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/release="+relID,
		"--field-selector=status.phase=Running", "-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`)
	if err != nil {
		t.Fatalf("pods of %s: %v %s", relID, err, out)
	}
	return strings.Fields(out)
}

func TestWorkerDeploysAndRollsBack(t *testing.T) {
	api, gh, team := workloadsE2E(t)
	p := ensureProject(t, api, gh, team, workerRepo, workerSlug)
	ns := teamNamespace(t, team)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,svc,httproute,penv,prel", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "pods")
			dumpDiagnostics(t, "workload-worker", append(extra, out, desc)...)
		}
	})
	logsOf := func(relID string) string {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "logs", "-l", "ployd.dev/release="+relID, "-c", "app", "--tail=20")
		return out
	}

	sha := fakePush(t, gh, map[string]any{"repo": workerRepo, "branch": "main"})
	lastBuild = waitForServerBuild(t, api, p.ID, sha)
	_, first, firstID := runningRelease(t, ns, p.ID, "the worker's first release to run", "")
	if n := len(podsOf(t, ns, firstID)); n != 2 {
		t.Fatalf("%d worker pods, want 2 ([worker] replicas)", n)
	}
	waitFor(t, probeTimeout, "the worker to log", func() error {
		if !strings.Contains(logsOf(firstID), fixtures.WorkerAppLog) {
			return fmt.Errorf("no %q in %q", fixtures.WorkerAppLog, logsOf(firstID))
		}
		return nil
	})
	// No Service, no route and no probe: a worker takes no traffic.
	if out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "svc,httproute", "-l", "ployd.dev/project="+p.ID, "-o", "name"); strings.TrimSpace(out) != "" &&
		!strings.Contains(out, "No resources found") {
		t.Fatalf("a worker has a Service or route: %s", out)
	}
	if out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy", "-l", "ployd.dev/project="+p.ID,
		"-o", "jsonpath={.items[0].spec.template.spec.containers[0].readinessProbe}{.items[0].spec.template.spec.containers[0].ports}"); strings.TrimSpace(out) != "" {
		t.Fatalf("a worker has a port or readiness probe: %s", out)
	}

	// Second push: generation v2 replaces the pods.
	src, err := fs.ReadFile(fixtures.WorkerApp(), "worker.js")
	if err != nil {
		t.Fatal(err)
	}
	sha2 := fakePush(t, gh, map[string]any{"repo": workerRepo, "branch": "main", "message": "Second generation",
		"files": map[string]string{"worker.js": strings.Replace(string(src), `"v1"`, `"v2"`, 1)}})
	lastBuild = waitForServerBuild(t, api, p.ID, sha2)
	envID, second, secondID := runningRelease(t, ns, p.ID, "the worker's second release to run", first)
	waitFor(t, probeTimeout, "the second generation to log", func() error {
		if !strings.Contains(logsOf(secondID), "worker-app v2 heartbeat") {
			return fmt.Errorf("log %q", logsOf(secondID))
		}
		return nil
	})

	// Rollback: the first release's image runs again, as a new release.
	rollbackTo(t, api, envID, firstID)
	_, _, third := runningRelease(t, ns, p.ID, "the rollback to run", second)
	waitFor(t, probeTimeout, "the first generation to log again", func() error {
		l := logsOf(third)
		if !strings.Contains(l, fixtures.WorkerAppLog) || strings.Contains(l, "v2") {
			return fmt.Errorf("log %q", l)
		}
		return nil
	})
	if n := len(podsOf(t, ns, third)); n != 2 {
		t.Fatalf("%d pods after the rollback, want 2", n)
	}
}

func TestImageDeploysAndRollsBack(t *testing.T) {
	api, gh, team := workloadsE2E(t)
	p := ensureProject(t, api, gh, team, imageRepo, imageSlug)
	ns := teamNamespace(t, team)
	host := imageSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,svc,httproute,penv,prel", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "pods")
			dumpDiagnostics(t, "workload-image", out, desc)
		}
	})
	imageOf := func(relID string) string {
		pods := podsOf(t, ns, relID)
		if len(pods) == 0 {
			return ""
		}
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "pod", pods[0], "-o", "jsonpath={.spec.containers[0].image}")
		return strings.TrimSpace(out)
	}

	// The fixture as committed: pinned by digest, no build pod.
	sha := fakePush(t, gh, map[string]any{"repo": imageRepo, "branch": "main"})
	waitForBuild(t, api, p.ID, sha)
	_, first, firstID := runningRelease(t, ns, p.ID, "the image's first release to run", "")
	client := edgeClient(t)
	waitForPage(t, client, "https://"+host+"/", fixtures.ImageAppText)
	if got := imageOf(firstID); got != nginxImage {
		t.Fatalf("pod image %q, want %q", got, nginxImage)
	}
	row := psql(t, fmt.Sprintf(`SELECT workload, image_ref FROM releases WHERE id = '%s'`, firstID))
	if row != "image|"+nginxImage {
		t.Fatalf("release row %q", row)
	}

	// An image from a registry outside the allowlist is refused: the build
	// fails and the environment keeps serving.
	push := func(msg, toml string) string {
		return fakePush(t, gh, map[string]any{"repo": imageRepo, "branch": "main", "message": msg,
			"files": map[string]string{"ployd.toml": toml}})
	}
	const server = "\n[server]\nport = 8080\nhealth_path = \"/\"\n"
	shaBad := push("Disallowed registry", "[image]\nref = \"quay.io/acme/app:1.0\"\n"+server)
	waitFor(t, buildTimeout, "the build of a disallowed registry to fail", func() error {
		var list struct {
			Items []build `json:"items"`
		}
		api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+p.ID+"/builds?branch=main&limit=50", nil, &list)
		for _, b := range list.Items {
			if b.CommitSHA == shaBad && b.Status == "failed" {
				if log := api.buildLog(b.ID); !strings.Contains(log, "not allowed") {
					t.Fatalf("build log %q", log)
				}
				return nil
			}
		}
		return fmt.Errorf("no failed build of %s yet", shaBad[:12])
	})
	if _, _, cur := productionState(t, ns, p.ID); cur != first {
		t.Fatalf("current release moved to %s after a refused image", cur)
	}

	// A tag is resolved to a digest at deploy time.
	sha2 := push("Another version", "[image]\nref = \"docker.io/nginxinc/nginx-unprivileged:1.28-alpine\"\n"+server)
	waitForBuild(t, api, p.ID, sha2)
	envID, second, secondID := runningRelease(t, ns, p.ID, "the image's second release to run", first)
	if got := imageOf(secondID); !strings.HasPrefix(got, "docker.io/nginxinc/nginx-unprivileged@sha256:") || got == nginxImage {
		t.Fatalf("second release's pod image %q", got)
	}

	// Rollback: the first digest runs again.
	rollbackTo(t, api, envID, firstID)
	_, _, third := runningRelease(t, ns, p.ID, "the rollback to run", second)
	if got := imageOf(third); got != nginxImage {
		t.Fatalf("after the rollback the pod image is %q, want %q", got, nginxImage)
	}
	waitForPage(t, client, "https://"+host+"/", fixtures.ImageAppText)
}

// bundleObjects lists the names of a project's bundle objects of one kind.
func bundleObjects(t *testing.T, ns, projectID, kind string) []string {
	t.Helper()
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", kind, "-l", "ployd.dev/project="+projectID+",ployd.dev/bundle=true",
		"-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`)
	if err != nil {
		t.Fatalf("get %s: %v %s", kind, err, out)
	}
	return strings.Fields(out)
}

// onlyBundleObject waits for a bundle to hold exactly one object of kind
// whose name starts with prefix, and returns the name.
func onlyBundleObject(t *testing.T, ns, projectID, kind, prefix, not string) string {
	t.Helper()
	var name string
	waitFor(t, probeTimeout, "one "+kind+" "+prefix+"*", func() error {
		names := bundleObjects(t, ns, projectID, kind)
		if len(names) != 1 || !strings.HasPrefix(names[0], prefix) || names[0] == not {
			return fmt.Errorf("%s %v", kind, names)
		}
		name = names[0]
		return nil
	})
	return name
}

func waitForFailedBuild(t *testing.T, api *apiClient, projectID, sha, want string) {
	t.Helper()
	waitFor(t, buildTimeout, "the build of "+sha[:12]+" to fail", func() error {
		var list struct {
			Items []build `json:"items"`
		}
		api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+projectID+"/builds?branch=main&limit=50", nil, &list)
		for _, b := range list.Items {
			if b.CommitSHA == sha && b.Status == "failed" {
				if log := api.buildLog(b.ID); !strings.Contains(log, want) {
					t.Fatalf("build log %q does not say %q", log, want)
				}
				return nil
			}
		}
		return fmt.Errorf("no failed build of %s yet", sha[:12])
	})
}

// deployBundleApp is the shared body of the manifests and helm tests: the
// first release serves and owns one ConfigMap (kind cm, name prefix), a
// second push that changes it replaces the ConfigMap (the old one is
// pruned), and a rollback brings the first one back.
func deployBundleApp(t *testing.T, repo, slug, cmPrefix, file, from, to string, fsys fs.FS, secret map[string]string, check func(ns, projectID string)) {
	api, gh, team := workloadsE2E(t)
	p := ensureProject(t, api, gh, team, repo, slug)
	ns := teamNamespace(t, team)
	host := slug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,svc,cm,httproute,penv,prel", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "deploy,pods")
			dumpDiagnostics(t, "workload-"+slug, out, desc)
		}
	})
	releaseOf := func(deploy string) string {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy", deploy, "-o", `jsonpath={.metadata.labels.ployd\.dev/release}`)
		return strings.TrimSpace(out)
	}

	sha := fakePush(t, gh, map[string]any{"repo": repo, "branch": "main"})
	waitForBuild(t, api, p.ID, sha)
	_, first, firstID := runningRelease(t, ns, p.ID, "the first release to run", "")
	client := edgeClient(t)
	waitForPage(t, client, "https://"+host+"/", fixtures.ImageAppText)
	cm1 := onlyBundleObject(t, ns, p.ID, "cm", cmPrefix, "")
	check(ns, p.ID)

	// A Secret is not an allowed kind: the build fails and the release keeps serving.
	shaBad := fakePush(t, gh, map[string]any{"repo": repo, "branch": "main", "message": "A Secret",
		"files": secret})
	waitForFailedBuild(t, api, p.ID, shaBad, "Secret")
	if _, _, cur := productionState(t, ns, p.ID); cur != first {
		t.Fatalf("current release moved to %s after a refused bundle", cur)
	}

	// Second push: the generated ConfigMap has another name, the old one is pruned.
	src, err := fs.ReadFile(fsys, file)
	if err != nil {
		t.Fatal(err)
	}
	// The fake keeps every pushed file, so the refused push's files are put back as they were.
	files := map[string]string{}
	for name := range secret {
		orig, err := fs.ReadFile(fsys, name)
		if err != nil {
			t.Fatalf("the refused push must overwrite a fixture file: %v", err)
		}
		files[name] = string(orig)
	}
	files[file] = strings.Replace(string(src), from, to, 1)
	sha2 := fakePush(t, gh, map[string]any{"repo": repo, "branch": "main", "message": "Second generation",
		"files": files})
	waitForBuild(t, api, p.ID, sha2)
	envID, second, _ := runningRelease(t, ns, p.ID, "the second release to run", first)
	cm2 := onlyBundleObject(t, ns, p.ID, "cm", cmPrefix, cm1)
	waitFor(t, probeTimeout, "the Deployment to run the second release", func() error {
		if got := releaseOf(deployName(t, ns, p.ID)); got != strings.Replace(second, "-", "_", 1) {
			return fmt.Errorf("release label %q", got)
		}
		return nil
	})

	// Rollback: the first bundle is applied again, the second's ConfigMap pruned.
	rollbackTo(t, api, envID, firstID)
	_, third, _ := runningRelease(t, ns, p.ID, "the rollback to run", second)
	if got := onlyBundleObject(t, ns, p.ID, "cm", cmPrefix, cm2); got != cm1 {
		t.Fatalf("after the rollback the ConfigMap is %s, want %s", got, cm1)
	}
	waitFor(t, probeTimeout, "the Deployment to run the rollback", func() error {
		if got := releaseOf(deployName(t, ns, p.ID)); got != strings.Replace(third, "-", "_", 1) {
			return fmt.Errorf("release label %q", got)
		}
		return nil
	})
	waitForPage(t, client, "https://"+host+"/", fixtures.ImageAppText)
}

func deployName(t *testing.T, ns, projectID string) string {
	t.Helper()
	names := bundleObjects(t, ns, projectID, "deploy")
	if len(names) != 1 {
		t.Fatalf("deployments %v", names)
	}
	return names[0]
}

func TestManifestsDeploysAndRollsBack(t *testing.T) {
	kust, err := fs.ReadFile(fixtures.ManifestsApp(), "k8s/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	secret := map[string]string{"k8s/kustomization.yaml": string(kust) + "secretGenerator:\n  - name: s\n    literals: [a=b]\n"}
	deployBundleApp(t, "acme/manifests-app", "manifests-app", "banner-", "k8s/kustomization.yaml", "text=v1", "text=v2",
		fixtures.ManifestsApp(), secret, func(ns, projectID string) {
			if got := bundleObjects(t, ns, projectID, "svc"); len(got) != 1 || got[0] != "web" {
				t.Fatalf("services %v", got)
			}
			if got := deployName(t, ns, projectID); got != "web" {
				t.Fatalf("deployment %s", got)
			}
		})
}

func TestHelmDeploysAndRollsBack(t *testing.T) {
	secret := map[string]string{"chart/templates/hook.yaml": "apiVersion: v1\nkind: Secret\nmetadata: {name: s}\n"}
	deployBundleApp(t, "acme/helm-app", "helm-app", "hello-banner-", "values.yaml", "message: v1", "message: v2",
		fixtures.HelmApp(), secret, func(ns, projectID string) {
			if got := deployName(t, ns, projectID); got != "hello-web" {
				t.Fatalf("deployment %s", got)
			}
			// The chart's pre-install hook Job is never run.
			if out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "jobs", "-o", "name"); strings.Contains(out, "hello-hook") {
				t.Fatalf("the Helm hook ran: %s", out)
			}
		})
}

// WP-29, stateful and sidecars:
//
//   - stateful (acme/stateful-app): a Node server with a 1Gi volume at
//     /data. A note written through the first release survives a second
//     release and a rollback to the first (the release switch keeps the
//     data); it runs as pod <env>-0 of a StatefulSet whose production
//     volumes are retained.
//   - sidecars (acme/sidecar-app): a Node server whose pod has a native
//     nginx sidecar (public image, pinned by digest) that the app reaches
//     on localhost:8080, through a second release and a rollback.

const (
	statefulRepo = "acme/stateful-app"
	statefulSlug = "stateful-app"
	sidecarRepo  = "acme/sidecar-app"
	sidecarSlug  = "sidecar-app"
)

func kubectlOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runE(30*time.Second, "kubectl", args...)
	if err != nil {
		t.Fatalf("kubectl %s: %v %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

func replaceGeneration(t *testing.T, fsys fs.FS) map[string]string {
	t.Helper()
	src, err := fs.ReadFile(fsys, "server.js")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"server.js": strings.Replace(string(src), `"v1"`, `"v2"`, 1)}
}

func TestStatefulDeploysAndRollsBack(t *testing.T) {
	api, gh, team := workloadsE2E(t)
	p := ensureProject(t, api, gh, team, statefulRepo, statefulSlug)
	ns := teamNamespace(t, team)
	host := statefulSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "sts,pods,pvc,svc,httproute,penv,prel", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "sts,pods,pvc")
			dumpDiagnostics(t, "workload-stateful", append(extra, out, desc)...)
		}
	})

	sha := fakePush(t, gh, map[string]any{"repo": statefulRepo, "branch": "main"})
	lastBuild = waitForServerBuild(t, api, p.ID, sha)
	envID, first, firstID := runningRelease(t, ns, p.ID, "the stateful app's first release to run", "")
	client := edgeClient(t)
	url := "https://" + host
	waitForPage(t, client, url+"/", fixtures.StatefulAppText+"(none)")

	// A StatefulSet with a retained 1Gi volume, pod <env>-0.
	sel := "ployd.dev/project=" + p.ID
	if got := kubectlOut(t, "-n", ns, "get", "sts", "-l", sel, "-o",
		`jsonpath={.items[0].spec.persistentVolumeClaimRetentionPolicy.whenDeleted}/{.items[0].spec.volumeClaimTemplates[0].spec.resources.requests.storage}/{.items[0].spec.podManagementPolicy}`); got != "Retain/1Gi/OrderedReady" {
		t.Fatalf("StatefulSet retention/size/policy %q", got)
	}
	if got := kubectlOut(t, "-n", ns, "get", "pvc", "-l", sel, "-o", `jsonpath={range .items[*]}{.metadata.name} {.status.phase} {.spec.resources.requests.storage}{"\n"}{end}`); !strings.HasSuffix(got, " Bound 1Gi") || strings.Count(got, "\n") != 0 {
		t.Fatalf("PVCs %q, want one bound 1Gi volume", got)
	}
	if pods := podsOf(t, ns, firstID); len(pods) != 1 || !strings.HasSuffix(pods[0], "-0") {
		t.Fatalf("pods %v, want <env>-0", pods)
	}

	// Write a note, deploy generation 2, roll back: the note stays.
	waitForPage(t, client, url+"/write?text=kept-across-rollback", "wrote the note")
	waitForPage(t, client, url+"/", fixtures.StatefulAppText+"kept-across-rollback")
	sha2 := fakePush(t, gh, map[string]any{"repo": statefulRepo, "branch": "main", "message": "Second generation",
		"files": replaceGeneration(t, fixtures.StatefulApp())})
	lastBuild = waitForServerBuild(t, api, p.ID, sha2)
	_, second, _ := runningRelease(t, ns, p.ID, "the stateful app's second release to run", first)
	waitForPage(t, client, url+"/", "stateful-app v2 note: kept-across-rollback")

	rollbackTo(t, api, envID, firstID)
	runningRelease(t, ns, p.ID, "the rollback to run", second)
	waitForPage(t, client, url+"/", fixtures.StatefulAppText+"kept-across-rollback")
	if n := len(strings.Fields(kubectlOut(t, "-n", ns, "get", "pvc", "-l", sel, "-o", "name"))); n != 1 {
		t.Fatalf("%d PVCs after the rollback, want the one volume", n)
	}
}

func TestSidecarsDeployAndRollBack(t *testing.T) {
	api, gh, team := workloadsE2E(t)
	p := ensureProject(t, api, gh, team, sidecarRepo, sidecarSlug)
	ns := teamNamespace(t, team)
	host := sidecarSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,pods,svc,httproute,penv,prel", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "pods")
			dumpDiagnostics(t, "workload-sidecars", append(extra, out, desc)...)
		}
	})
	sidecarOf := func(relID string) string {
		pods := podsOf(t, ns, relID)
		if len(pods) == 0 {
			return ""
		}
		return kubectlOut(t, "-n", ns, "get", "pod", pods[0], "-o",
			`jsonpath={.spec.initContainers[?(@.name=="nginx")].restartPolicy} {.spec.initContainers[?(@.name=="nginx")].image} {.spec.initContainers[?(@.name=="nginx")].securityContext.privileged} {.spec.hostNetwork}`)
	}
	const want = "Always " + nginxImage // the empty privileged and hostNetwork fields trim away

	sha := fakePush(t, gh, map[string]any{"repo": sidecarRepo, "branch": "main"})
	lastBuild = waitForServerBuild(t, api, p.ID, sha)
	envID, first, firstID := runningRelease(t, ns, p.ID, "the sidecar app's first release to run", "")
	client := edgeClient(t)
	url := "https://" + host
	// The app reaches the sidecar on localhost.
	waitForPage(t, client, url+"/via-sidecar", fixtures.SidecarAppText)
	waitForPage(t, client, url+"/via-sidecar", fixtures.ImageAppText)
	if got := sidecarOf(firstID); got != want {
		t.Fatalf("sidecar %q, want a native sidecar of %q: %q", got, nginxImage, want)
	}

	sha2 := fakePush(t, gh, map[string]any{"repo": sidecarRepo, "branch": "main", "message": "Second generation",
		"files": replaceGeneration(t, fixtures.SidecarApp())})
	lastBuild = waitForServerBuild(t, api, p.ID, sha2)
	_, second, secondID := runningRelease(t, ns, p.ID, "the sidecar app's second release to run", first)
	waitForPage(t, client, url+"/via-sidecar", "sidecar-app v2 reached the sidecar: 200")
	if got := sidecarOf(secondID); got != want {
		t.Fatalf("second release's sidecar %q, want %q", got, want)
	}

	rollbackTo(t, api, envID, firstID)
	_, _, third := runningRelease(t, ns, p.ID, "the rollback to run", second)
	waitForPage(t, client, url+"/via-sidecar", fixtures.SidecarAppText)
	if got := sidecarOf(third); got != want {
		t.Fatalf("sidecar after the rollback %q, want %q", got, want)
	}
}
