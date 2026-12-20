// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package fixtures embeds the test repositories that cmd/fake-github serves
// and the e2e suite deploys. Only the files a repository would hold are
// embedded: node_modules and dist from a local build are left out.
package fixtures

import (
	"embed"
	"io/fs"
)

//go:embed vite-spa/index.html vite-spa/package.json vite-spa/package-lock.json vite-spa/ployd.toml vite-spa/src
//go:embed express-app/package.json express-app/package-lock.json express-app/ployd.toml express-app/server.js
//go:embed sqlite-app/package.json sqlite-app/package-lock.json sqlite-app/ployd.toml sqlite-app/server.js sqlite-app/migrate.js
//go:embed next-isr/package.json next-isr/package-lock.json next-isr/ployd.toml next-isr/next.config.mjs next-isr/tsconfig.json next-isr/app next-isr/public
//go:embed worker-app/package.json worker-app/package-lock.json worker-app/ployd.toml worker-app/worker.js
//go:embed image-app/ployd.toml
//go:embed manifests-app/ployd.toml manifests-app/k8s
//go:embed helm-app/ployd.toml helm-app/values.yaml helm-app/chart
//go:embed stateful-app/package.json stateful-app/package-lock.json stateful-app/ployd.toml stateful-app/server.js
//go:embed sidecar-app/package.json sidecar-app/package-lock.json sidecar-app/ployd.toml sidecar-app/server.js
var files embed.FS

// Repo is a fixture repository the fake GitHub serves.
type Repo struct {
	Owner, Name string
	// Files is the repository's tree.
	Files fs.FS
}

// Repos lists every fixture repository.
func Repos() []Repo {
	return append([]Repo{
		{Owner: "acme", Name: "vite-spa", Files: sub("vite-spa")},
		{Owner: "acme", Name: "express-app", Files: sub("express-app")},
		{Owner: "acme", Name: "next-isr", Files: sub("next-isr")},
		{Owner: "acme", Name: "sqlite-app", Files: sub("sqlite-app")},
		{Owner: "acme", Name: "worker-app", Files: sub("worker-app")},
		{Owner: "acme", Name: "image-app", Files: sub("image-app")},
		{Owner: "acme", Name: "manifests-app", Files: sub("manifests-app")},
		{Owner: "acme", Name: "helm-app", Files: sub("helm-app")},
		{Owner: "acme", Name: "stateful-app", Files: sub("stateful-app")},
		{Owner: "acme", Name: "sidecar-app", Files: sub("sidecar-app")},
	}, BenchRepos()...)
}

// ExpressApp is test/fixtures/express-app (WP-13), served as
// acme/express-app: a Node server built into an image.
func ExpressApp() fs.FS { return sub("express-app") }

// ExpressAppText is the sentence express-app answers "/" with.
const ExpressAppText = "Hello from the Ployd express-app fixture"

// SQLiteApp is test/fixtures/sqlite-app (WP-21), served as acme/sqlite-app:
// a Node server with a SQLite database (node:sqlite) and a pre-deploy
// migration.
func SQLiteApp() fs.FS { return sub("sqlite-app") }

// SQLiteAppText is the sentence sqlite-app answers "/" with.
const SQLiteAppText = "Hello from the Ployd sqlite-app fixture"

// WorkerApp is test/fixtures/worker-app (WP-29), served as acme/worker-app:
// a Node process with no port ([worker] in ployd.toml).
func WorkerApp() fs.FS { return sub("worker-app") }

// WorkerAppLog is the line worker-app's first generation logs every second;
// a second generation (worker.js with "v2" for "v1") logs the same with v2.
const WorkerAppLog = "worker-app v1 heartbeat"

// ImageApp is test/fixtures/image-app (WP-29), served as acme/image-app: a
// ployd.toml that names a public nginx image and nothing else.
func ImageApp() fs.FS { return sub("image-app") }

// ImageAppText is a sentence of the image's home page.
const ImageAppText = "Welcome to nginx!"

// ManifestsApp is test/fixtures/manifests-app (WP-29), served as
// acme/manifests-app: a Kustomize directory (nginx Deployment and Service,
// a generated ConfigMap) deployed as a manifests workload.
func ManifestsApp() fs.FS { return sub("manifests-app") }

// HelmApp is test/fixtures/helm-app (WP-29), served as acme/helm-app: a
// small chart (nginx Deployment, Service, a ConfigMap named after its
// message, and a hook that must not run) deployed as a helm workload.
func HelmApp() fs.FS { return sub("helm-app") }

// StatefulApp is test/fixtures/stateful-app (WP-29), served as
// acme/stateful-app: a Node server that keeps a note on its volume.
func StatefulApp() fs.FS { return sub("stateful-app") }

// StatefulAppText is what stateful-app's first generation answers "/" with,
// before the note.
const StatefulAppText = "stateful-app v1 note: "

// SidecarApp is test/fixtures/sidecar-app (WP-29), served as
// acme/sidecar-app: a Node server with an nginx sidecar.
func SidecarApp() fs.FS { return sub("sidecar-app") }

// SidecarAppText is what /via-sidecar answers with when it reached the
// sidecar (nginx's home page follows).
const SidecarAppText = "sidecar-app v1 reached the sidecar: 200"

// NextISR is test/fixtures/next-isr (WP-15), served as acme/next-isr: a
// Next.js server with an ISR page and revalidatePath, whose config the
// builder wraps to build standalone.
func NextISR() fs.FS { return sub("next-isr") }

// NextISRText is the sentence next-isr's home page shows.
const NextISRText = "Hello from the Ployd next-isr fixture"

// ViteSPA is test/fixtures/vite-spa, served as acme/vite-spa.
func ViteSPA() fs.FS { return sub("vite-spa") }

func sub(dir string) fs.FS {
	f, err := fs.Sub(files, dir)
	if err != nil {
		panic(err) // the embed pattern guarantees dir exists
	}
	return f
}

// ViteSPAText is a sentence in vite-spa's index.html that the e2e suite
// looks for on the deployed site.
const ViteSPAText = "Hello from the Ployd vite-spa fixture"
