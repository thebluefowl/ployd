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
