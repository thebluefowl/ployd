// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package fixtures

import (
	"embed"
	"io/fs"
)

// The benchmark fixtures (WP-11), as committed: sources, lockfiles and
// config, never node_modules or build output. vite-react-50k is its seed
// only; its 50k generated lines come from test/fixtures/gen.
//
//go:embed vite-react-50k/index.html vite-react-50k/package.json vite-react-50k/package-lock.json vite-react-50k/ployd.toml vite-react-50k/vite.config.js vite-react-50k/src/main.jsx vite-react-50k/src/App.jsx vite-react-50k/src/marker.js
//go:embed next-standalone/package.json next-standalone/package-lock.json next-standalone/ployd.toml next-standalone/next.config.mjs next-standalone/tsconfig.json next-standalone/app next-standalone/lib
//go:embed nestjs/package.json nestjs/package-lock.json nestjs/ployd.toml nestjs/tsconfig.json nestjs/src
//go:embed pnpm-monorepo/package.json pnpm-monorepo/pnpm-lock.yaml pnpm-monorepo/pnpm-workspace.yaml pnpm-monorepo/ployd.toml pnpm-monorepo/apps/web/package.json pnpm-monorepo/apps/web/index.html pnpm-monorepo/apps/web/src pnpm-monorepo/packages/ui/package.json pnpm-monorepo/packages/ui/src
//go:embed next-finmo-shape/package.json next-finmo-shape/package-lock.json next-finmo-shape/ployd.toml next-finmo-shape/vercel.json next-finmo-shape/.env.example next-finmo-shape/next.config.mjs next-finmo-shape/tsconfig.json next-finmo-shape/middleware.ts next-finmo-shape/app next-finmo-shape/lib next-finmo-shape/public next-finmo-shape/scripts next-finmo-shape/vendor
var benchFiles embed.FS

// BenchFixtures names the benchmark fixtures, each a directory here and a
// repository acme/<name> in the fake GitHub.
var BenchFixtures = []string{"vite-react-50k", "next-standalone", "nestjs", "pnpm-monorepo", "next-finmo-shape"}

// BenchRepos are the benchmark fixtures as fake GitHub repositories.
func BenchRepos() []Repo {
	repos := make([]Repo, 0, len(BenchFixtures))
	for _, name := range BenchFixtures {
		repos = append(repos, Repo{Owner: "acme", Name: name, Files: Bench(name)})
	}
	return repos
}

// Bench is the committed tree of benchmark fixture name.
func Bench(name string) fs.FS {
	f, err := fs.Sub(benchFiles, name)
	if err != nil {
		panic(err) // fs.Sub fails only on an invalid name
	}
	return f
}
