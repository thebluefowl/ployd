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

// WP-29: [stateful] on a Node server (built) or an [image].
func TestStatefulPlan(t *testing.T) {
	p := resolve(t, map[string]string{"package.json": serverPkg,
		"ployd.toml": "[stateful]\nsize = \"5Gi\"\nmount_path = \"/data\"\nreplicas = 2\n[server]\nport = 8080\n"}, plan.Project{})
	if p.Workload != plan.WorkloadStateful || p.Stateful == nil || *p.Stateful != (plan.Stateful{Size: "5Gi", MountPath: "/data", Replicas: 2}) {
		t.Fatalf("%+v", p)
	}
	if p.Image != nil || p.Server.Port != 8080 || !plan.IsServerImage(p.Workload) {
		t.Fatalf("a built stateful app has a server and no [image]: %+v", p)
	}
}

func TestStatefulFromImage(t *testing.T) {
	p := resolve(t, map[string]string{"ployd.toml": "[image]\nref = \"ghcr.io/a/db@" + digest64 +
		"\"\n[stateful]\nsize = \"1Gi\"\nmount_path = \"/var/lib/db\"\n[server]\nport = 5000\n"}, plan.Project{})
	if p.Workload != plan.WorkloadStateful || p.Image == nil || p.Stateful.Replicas != 0 || p.Server.Port != 5000 {
		t.Fatalf("%+v", p)
	}
}

func TestStatefulErrors(t *testing.T) {
	st := "[stateful]\nsize = \"1Gi\"\nmount_path = \"/data\"\n"
	cases := map[string]struct {
		files map[string]string
		want  string
	}{
		"spa":          {map[string]string{"ployd.toml": st}, "needs a server app"},
		"worker":       {map[string]string{"package.json": serverPkg, "ployd.toml": st + "[worker]\n"}, "one workload"},
		"no size":      {map[string]string{"package.json": serverPkg, "ployd.toml": "[stateful]\nmount_path = \"/data\"\n"}, "size"},
		"bad size":     {map[string]string{"package.json": serverPkg, "ployd.toml": "[stateful]\nsize = \"1.5Gi\"\nmount_path = \"/data\"\n"}, "size"},
		"no mount":     {map[string]string{"package.json": serverPkg, "ployd.toml": "[stateful]\nsize = \"1Gi\"\n"}, "mount_path"},
		"root mount":   {map[string]string{"package.json": serverPkg, "ployd.toml": "[stateful]\nsize = \"1Gi\"\nmount_path = \"/\"\n"}, "mount_path"},
		"etc mount":    {map[string]string{"package.json": serverPkg, "ployd.toml": "[stateful]\nsize = \"1Gi\"\nmount_path = \"/etc\"\n"}, "mount_path"},
		"dotdot mount": {map[string]string{"package.json": serverPkg, "ployd.toml": "[stateful]\nsize = \"1Gi\"\nmount_path = \"/data/../etc\"\n"}, "mount_path"},
		"relative":     {map[string]string{"package.json": serverPkg, "ployd.toml": "[stateful]\nsize = \"1Gi\"\nmount_path = \"data\"\n"}, "mount_path"},
		"replicas":     {map[string]string{"package.json": serverPkg, "ployd.toml": st + "replicas = 101\n"}, "replicas"},
		"pre-deploy":   {map[string]string{"package.json": serverPkg, "ployd.toml": st + "[deploy]\npre = \"x\"\n"}, "[deploy] pre"},
		"nextjs": {map[string]string{"package.json": `{"scripts":{"start":"next start"},"dependencies":{"next":"15","react":"19"}}`,
			"ployd.toml": st}, "Next.js"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			snap, err := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, c.files)))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = plan.Resolve(snap, plan.Project{}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
		})
	}
}

// WP-29: [[sidecars]] ride along with any workload that has a pod.
func TestSidecarsPlan(t *testing.T) {
	toml := "[[sidecars]]\nname = \"proxy\"\nimage = \"docker.io/nginxinc/nginx-unprivileged:1.27-alpine\"\nports = [8080]\n" +
		"start_before = true\ncommand = [\"nginx\", \"-g\", \"daemon off;\"]\nenv = { MODE = \"x\" }\nresources = { cpu = \"100m\", memory = \"128Mi\" }\n" +
		"[[sidecars]]\nname = \"agent\"\nimage = \"ghcr.io/a/agent@" + digest64 + "\"\n"
	for name, files := range map[string]map[string]string{
		"node-server": {"package.json": serverPkg, "ployd.toml": toml},
		"worker":      {"package.json": serverPkg, "ployd.toml": "[worker]\n" + toml},
		"image":       {"ployd.toml": "[image]\nref = \"ghcr.io/a/b:1\"\n[server]\nport = 9000\n" + toml},
		"stateful":    {"package.json": serverPkg, "ployd.toml": "[stateful]\nsize = \"1Gi\"\nmount_path = \"/data\"\n" + toml},
	} {
		t.Run(name, func(t *testing.T) {
			p := resolve(t, files, plan.Project{})
			if len(p.Sidecars) != 2 {
				t.Fatalf("%+v", p.Sidecars)
			}
			s := p.Sidecars[0]
			if s.Name != "proxy" || !s.StartBefore || s.Ports[0] != 8080 || s.Env["MODE"] != "x" || s.CPU != "100m" || s.Memory != "128Mi" ||
				len(s.Command) != 3 || s.Pinned != "" {
				t.Fatalf("%+v", s)
			}
		})
	}
}

func TestSidecarsErrors(t *testing.T) {
	sc := func(body string) map[string]string {
		return map[string]string{"package.json": serverPkg, "ployd.toml": "[[sidecars]]\n" + body}
	}
	const img = "image = \"ghcr.io/a/b:1\"\n"
	cases := map[string]struct {
		files map[string]string
		want  string
	}{
		"spa":        {map[string]string{"ployd.toml": "[[sidecars]]\nname = \"a\"\n" + img}, "static site"},
		"no name":    {sc(img), "name"},
		"app name":   {sc("name = \"app\"\n" + img), "name"},
		"upper name": {sc("name = \"Proxy\"\n" + img), "name"},
		"duplicate":  {sc("name = \"a\"\n" + img + "[[sidecars]]\nname = \"a\"\n" + img), "name"},
		"no host":    {sc("name = \"a\"\nimage = \"nginx:1\"\n"), "registry-host"},
		"latest":     {sc("name = \"a\"\nimage = \"ghcr.io/a/b:latest\"\n"), "latest"},
		"bad env":    {sc("name = \"a\"\n" + img + "env = { \"1X\" = \"v\" }\n"), "env name"},
		"main port":  {sc("name = \"a\"\n" + img + "ports = [3000]\n"), "port 3000"},
		"port twice": {sc("name = \"a\"\n" + img + "ports = [9000]\n[[sidecars]]\nname = \"b\"\n" + img + "ports = [9000]\n"), "port 9000"},
		"bad cpu":    {sc("name = \"a\"\n" + img + "resources = { cpu = \"lots\" }\n"), "resources"},
		"too many":   {sc(strings.Repeat("name = \"a\"\n"+img+"[[sidecars]]\n", 9) + "name = \"z\"\n" + img), "at most"},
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
