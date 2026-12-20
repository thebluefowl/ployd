// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/buildtest"
	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/build/source"
)

const digest64 = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// WP-29: [worker] makes a server-image build with no port.
func TestWorkerPlan(t *testing.T) {
	p := resolve(t, map[string]string{"package.json": `{"scripts":{"start":"node w.js"}}`,
		"ployd.toml": "[worker]\ncommand = \"node queue.js\"\nreplicas = 3\nshutdown_grace = \"45s\"\n"}, plan.Project{})
	if p.Workload != plan.WorkloadWorker || p.Worker == nil || p.Worker.Replicas != 3 {
		t.Fatalf("%+v", p)
	}
	if s := p.Server; s == nil || s.Start != "node queue.js" || s.ShutdownGraceSeconds != 45 || s.Port != 0 || s.Builder != plan.BuilderRailpack {
		t.Fatalf("server %+v", p.Server)
	}
	if !plan.IsServerImage(p.Workload) {
		t.Fatal("a worker's image is built by the build pod")
	}
	// An Express app with a [worker] table is still a worker, not a node-server.
	p = resolve(t, map[string]string{"package.json": serverPkg, "ployd.toml": "[worker]\n"}, plan.Project{})
	if p.Workload != plan.WorkloadWorker || p.Server.Start != "" {
		t.Fatalf("%+v", p)
	}
}

func TestWorkerAndImageErrors(t *testing.T) {
	cases := map[string]struct {
		files map[string]string
		want  string
	}{
		"no package.json":   {map[string]string{"ployd.toml": "[worker]\n"}, "package.json"},
		"worker with port":  {map[string]string{"package.json": serverPkg, "ployd.toml": "[worker]\n[server]\nport = 80\n"}, "[server]"},
		"bad replicas":      {map[string]string{"package.json": serverPkg, "ployd.toml": "[worker]\nreplicas = -1\n"}, "replicas"},
		"bad grace":         {map[string]string{"package.json": serverPkg, "ployd.toml": "[worker]\nshutdown_grace = \"x\"\n"}, "[worker] shutdown_grace"},
		"worker and image":  {map[string]string{"package.json": serverPkg, "ployd.toml": "[worker]\n[image]\nref = \"ghcr.io/a/b:1\"\n"}, "more than one"},
		"worker pre-deploy": {map[string]string{"package.json": serverPkg, "ployd.toml": "[worker]\n[deploy]\npre = \"x\"\n"}, "[deploy] pre"},
		"image no host":     {map[string]string{"ployd.toml": "[image]\nref = \"nginx:1.27\"\n"}, "registry-host"},
		"image latest":      {map[string]string{"ployd.toml": "[image]\nref = \"ghcr.io/a/b:latest\"\n"}, "latest"},
		"image no tag":      {map[string]string{"ployd.toml": "[image]\nref = \"ghcr.io/a/b\"\n"}, "tag or a digest"},
		"image bad port":    {map[string]string{"ployd.toml": "[image]\nref = \"ghcr.io/a/b:1\"\n[server]\nport = 70000\n"}, "port"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			snap, err := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, c.files)))
			if err != nil {
				t.Fatal(err)
			}
			_, err = plan.Resolve(snap, plan.Project{})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
		})
	}
}

func TestImagePlan(t *testing.T) {
	p := resolve(t, map[string]string{"ployd.toml": "[image]\nref = \"docker.io/nginxinc/nginx-unprivileged:1.27-alpine\"\n[server]\nport = 8080\nhealth_path = \"/\"\n"},
		plan.Project{})
	if p.Workload != plan.WorkloadImage || p.Image == nil || p.Framework != "image" {
		t.Fatalf("%+v", p)
	}
	if s := p.Server; s.Port != 8080 || s.HealthPath != "/" || s.ShutdownGraceSeconds != 30 {
		t.Fatalf("server %+v", s)
	}
	// Without [server] the port is the platform default.
	p = resolve(t, map[string]string{"ployd.toml": "[image]\nref = \"ghcr.io/a/b@" + digest64 + "\"\n"}, plan.Project{})
	if p.Server.Port != plan.DefaultPort || p.Sync == nil {
		t.Fatalf("%+v", p)
	}
	if plan.IsServerImage(p.Workload) {
		t.Fatal("an image project builds nothing")
	}
}

func TestImageRef(t *testing.T) {
	r, err := plan.ParseImageRef("registry.example.com:5000/team/app:1.2@" + digest64)
	if err != nil || r.Host != "registry.example.com:5000" || r.Path != "team/app" || r.Tag != "1.2" || r.Digest != digest64 {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := plan.ParseImageRef("localhost/app:1"); err != nil {
		t.Fatal(err)
	}
	allow := []string{"ghcr.io/acme", "docker.io", " registry.example.com:5000/ "}
	for ref, ok := range map[string]bool{
		"ghcr.io/acme/app:1":              true,
		"ghcr.io/acme-evil/app:1":         false, // a prefix match is on path segments
		"ghcr.io/other/app:1":             false,
		"docker.io/library/nginx:1":       true,
		"registry.example.com:5000/a/b:1": true,
		"registry.example.com/a/b:1":      false,
		"quay.io/acme/app@" + digest64:    false,
	} {
		r, err := plan.ParseImageRef(ref)
		if err != nil {
			t.Fatal(ref, err)
		}
		if got := r.Allowed(allow); got != ok {
			t.Errorf("%s allowed %v, want %v", ref, got, ok)
		}
		if r.Allowed(nil) {
			t.Errorf("%s allowed by an empty list", ref)
		}
	}
}
