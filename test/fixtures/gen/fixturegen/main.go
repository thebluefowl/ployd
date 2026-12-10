// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command fixturegen writes the generated files of a benchmark fixture
// into its directory:
//
//	go run ./test/fixtures/gen/fixturegen -fixture next-finmo-shape
//	go run ./test/fixtures/gen/fixturegen -fixture vite-react-50k
//
// next-finmo-shape's output is committed (a test fails when it is stale);
// vite-react-50k's is not (src/generated is ignored by git).
//
// next-finmo-shape also vendors the built @ployd/functions package into
// vendor/ployd-functions (its file: dependency), so build it first:
//
//	pnpm --filter @ployd/functions build
//	go run ./test/fixtures/gen/fixturegen -fixture next-finmo-shape
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/thebluefowl/ployd/test/fixtures/gen"
)

func main() {
	fixture := flag.String("fixture", "", "next-finmo-shape or vite-react-50k")
	dir := flag.String("dir", "", "fixture directory (default test/fixtures/<fixture>)")
	lines := flag.Int("lines", gen.ViteReact50kLines, "vite-react-50k: generated lines")
	functions := flag.String("functions", filepath.Join("packages", "functions"), "next-finmo-shape: the built @ployd/functions package to vendor")
	flag.Parse()
	if err := run(*fixture, *dir, *lines, *functions); err != nil {
		fmt.Fprintln(os.Stderr, "fixturegen:", err)
		os.Exit(1)
	}
}

func run(fixture, dir string, lines int, functions string) error {
	if dir == "" {
		dir = filepath.Join("test", "fixtures", fixture)
	}
	var files map[string][]byte
	switch fixture {
	case "next-finmo-shape":
		files = gen.Finmo()
		vendored, err := gen.FunctionsVendor(functions)
		if err != nil {
			return err
		}
		for p, b := range vendored {
			files[p] = b
		}
		// A file the package no longer publishes must not stay behind.
		if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(gen.FunctionsVendorDir))); err != nil {
			return err
		}
	case "vite-react-50k":
		files = gen.ViteReact(lines)
		// Stale components from a larger run would still be built.
		if err := os.RemoveAll(filepath.Join(dir, gen.ViteReactDir)); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown fixture %q", fixture)
	}
	for _, p := range gen.Paths(files) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil { //nolint:gosec // repository sources, world-readable like the rest of the checkout
			return err
		}
		if err := os.WriteFile(full, files[p], 0o644); err != nil { //nolint:gosec // repository sources, world-readable like the rest of the checkout
			return err
		}
	}
	fmt.Printf("wrote %d files under %s\n", len(files), dir)
	return nil
}
