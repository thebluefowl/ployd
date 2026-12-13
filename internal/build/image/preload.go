// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package image

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// The @ployd/functions preload (WP-16), copied from
// packages/functions/preload by `make generate` (preload_test.go fails when
// the copies differ). Every server image gets it, so waitUntil (from
// @ployd/functions or an unmodified @vercel/functions) is tracked and the
// pod answers /__ployd/inflight for the operator's preStop drain and
// preview sleep, with no change to the app.
//
//go:generate sh -c "cp ../../../packages/functions/preload/core.cjs ../../../packages/functions/preload/index.cjs preload/"
//go:embed preload/core.cjs preload/index.cjs
var preloadFS embed.FS

// Where the preload lands: PreloadDir under the build context, which
// Railpack copies to /app in the image (its node provider deploys ".").
const (
	PreloadDir = ".ployd/functions"
	// PreloadPath is the file NODE_OPTIONS requires in the image.
	PreloadPath = "/app/" + PreloadDir + "/index.cjs"
)

// PreloadOption is what the image's NODE_OPTIONS carries.
const PreloadOption = "--require " + PreloadPath

// InstallPreload writes the preload's files under contextDir/PreloadDir.
//
// The directories are world-readable (0755) and the files 0644 because
// the image keeps the modes of the build context and the app runs as a
// different user (uid 1000, the restricted securityContext of app and
// pre-deploy pods) from the build: with 0750 directories Node could not
// open the preload and every server pod exited with "Cannot find module
// '/app/.ployd/functions/index.cjs'" (wave 7 e2e-previews and
// e2e-predeploy).
func InstallPreload(contextDir string) error {
	dir := filepath.Join(contextDir, filepath.FromSlash(PreloadDir))
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // read by the app's user in the image
		return fmt.Errorf("image: preload: %w", err)
	}
	// MkdirAll leaves an existing directory's mode alone and is subject
	// to the umask; set both levels explicitly.
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o755); err != nil { //nolint:gosec // read by the app's user in the image
			return fmt.Errorf("image: preload: %w", err)
		}
	}
	entries, err := preloadFS.ReadDir("preload")
	if err != nil {
		return err
	}
	for _, e := range entries {
		b, err := preloadFS.ReadFile(path.Join("preload", e.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o644); err != nil { //nolint:gosec // read by the app's user in the image
			return fmt.Errorf("image: preload: %w", err)
		}
	}
	return nil
}

// AddPreloadEnv sets NODE_OPTIONS in the Railpack plan's deploy variables
// (the image's ENV) so Node loads the preload before the app, keeping any
// NODE_OPTIONS the plan already had.
func AddPreloadEnv(planPath string) error {
	b, err := os.ReadFile(planPath) //nolint:gosec // our own work file
	if err != nil {
		return fmt.Errorf("image: reading the Railpack plan: %w", err)
	}
	var p map[string]any
	if err := json.Unmarshal(b, &p); err != nil {
		return fmt.Errorf("image: the Railpack plan: %w", err)
	}
	deploy, _ := p["deploy"].(map[string]any)
	if deploy == nil {
		deploy = map[string]any{}
		p["deploy"] = deploy
	}
	vars, _ := deploy["variables"].(map[string]any)
	if vars == nil {
		vars = map[string]any{}
		deploy["variables"] = vars
	}
	cur, _ := vars["NODE_OPTIONS"].(string)
	if !strings.Contains(cur, PreloadPath) {
		vars["NODE_OPTIONS"] = strings.TrimSpace(PreloadOption + " " + cur)
	}
	out, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(planPath, out, 0o600)
}
