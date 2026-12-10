// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"fmt"
	"strings"
	"time"
)

// Server is how a node-server image runs: what Release.spec.workload.
// nodeServer and the operator's Deployment are made from.
type Server struct {
	// Flavor is what detection saw ("express", "fastify", ... or "node");
	// informational, for the build log.
	Flavor string `json:"flavor,omitempty"`
	// Start overrides the image's start command (ployd.toml [server]
	// start); empty keeps the one Railpack found (the start script).
	Start string `json:"start,omitempty"`
	// Port the app listens on (PORT is set to it). Default 3000.
	Port int `json:"port"`
	// HealthPath for readiness; empty means a TCP check.
	HealthPath string `json:"healthPath,omitempty"`
	// ShutdownGraceSeconds is terminationGracePeriodSeconds.
	ShutdownGraceSeconds int64 `json:"shutdownGraceSeconds"`
	// RouteTimeoutSeconds is the Gateway's upstream timeout; 0 is the
	// default (60 s).
	RouteTimeoutSeconds int32 `json:"routeTimeoutSeconds,omitempty"`
	// InstallCommand and BuildCommand are ployd.toml's [build] install and
	// command when set; empty lets Railpack choose (with its cache mounts).
	InstallCommand string `json:"installCommand,omitempty"`
	BuildCommand   string `json:"buildCommand,omitempty"`
	// Builder is how the image is built: BuilderRailpack or
	// BuilderNextStandalone.
	Builder string `json:"builder,omitempty"`
}

// DefaultPort is a server's port when nothing names one.
const DefaultPort = 3000

// ServerDefaults are a framework's defaults, under ployd.toml [server].
type ServerDefaults struct {
	Port                 int
	HealthPath           string
	ShutdownGraceSeconds int64
	// Start is the start command when ployd.toml names none ("" keeps
	// the one Railpack finds).
	Start string
}

// ServerFramework is one kind of Node.js server app. Detection walks
// serverFrameworks in order: First entries are tried before the SPA
// frameworks (a Next.js app may also depend on React), the rest after
// them. WP-15 adds Next.js standalone and NestJS specifics by editing
// their entries (or adding new ones); nothing else changes.
type ServerFramework struct {
	// Name is the ployd.toml [build] framework value.
	Name     string
	First    bool
	Detect   func(pkg packageJSON) bool
	Defaults ServerDefaults
	// Flavor names what was detected, for the log.
	Flavor func(pkg packageJSON) string
	// Health returns a detected readiness path ("" for none).
	Health func(pkg packageJSON) string
	// Build returns the build command when the package has no build
	// script ("" for none).
	Build func(pkg packageJSON) string
}

// NestHealthPath is the readiness path of a NestJS app using
// @nestjs/terminus (its documented HealthController route).
const NestHealthPath = "/health"

// serverDeps are the HTTP server libraries that make a package with a
// start script a generic Node server.
var serverDeps = []string{"express", "fastify", "koa", "hono", "@hapi/hapi", "restify", "polka", "h3"}

var serverFrameworks = []ServerFramework{
	{Name: "nextjs", First: true, Detect: func(p packageJSON) bool { return p.has("next") },
		Defaults: ServerDefaults{Port: DefaultPort, ShutdownGraceSeconds: 90}},
	// NestJS: `nest build` (the build script) and `node dist/main`, with
	// @nestjs/terminus's conventional /health as the readiness path when
	// the app depends on it (WP-15).
	{Name: "nestjs", First: true, Detect: func(p packageJSON) bool { return p.has("@nestjs/core") },
		Defaults: ServerDefaults{Port: DefaultPort, ShutdownGraceSeconds: 30, Start: "node dist/main"},
		Health: func(p packageJSON) string {
			if p.has("@nestjs/terminus") {
				return NestHealthPath
			}
			return ""
		}},
	{Name: "node", Detect: func(p packageJSON) bool {
		if p.Scripts["start"] == "" {
			return false
		}
		return p.Scripts["build"] == "" || serverDep(p) != ""
	}, Defaults: ServerDefaults{Port: DefaultPort, ShutdownGraceSeconds: 30},
		Flavor: func(p packageJSON) string { return firstNonEmpty(serverDep(p), "node") }},
}

func serverDep(p packageJSON) string {
	for _, d := range serverDeps {
		if p.has(d) {
			return d
		}
	}
	return ""
}

func serverFramework(name string) (ServerFramework, bool) {
	for _, sf := range serverFrameworks {
		if sf.Name == name {
			return sf, true
		}
	}
	return ServerFramework{}, false
}

// tomlServer is ployd.toml's [server] table.
type tomlServer struct {
	Start         string `toml:"start"`
	Port          int    `toml:"port"`
	HealthPath    string `toml:"health_path"`
	RouteTimeout  string `toml:"route_timeout"`
	ShutdownGrace string `toml:"shutdown_grace"`
}

func resolveServer(sf ServerFramework, t tomlServer, pkg packageJSON) (*Server, error) {
	s := &Server{Start: firstNonEmpty(strings.TrimSpace(t.Start), sf.Defaults.Start), Port: sf.Defaults.Port,
		HealthPath: sf.Defaults.HealthPath, ShutdownGraceSeconds: sf.Defaults.ShutdownGraceSeconds}
	if sf.Health != nil && s.HealthPath == "" {
		s.HealthPath = sf.Health(pkg)
	}
	if sf.Flavor != nil {
		s.Flavor = sf.Flavor(pkg)
	} else {
		s.Flavor = sf.Name
	}
	if s.Port == 0 {
		s.Port = DefaultPort
	}
	if t.Port != 0 {
		if t.Port < 1 || t.Port > 65535 {
			return nil, fmt.Errorf("plan: [server] port %d is not 1-65535", t.Port)
		}
		s.Port = t.Port
	}
	if t.HealthPath != "" {
		if !strings.HasPrefix(t.HealthPath, "/") {
			return nil, fmt.Errorf("plan: [server] health_path %q must start with /", t.HealthPath)
		}
		s.HealthPath = t.HealthPath
	}
	if t.ShutdownGrace != "" {
		d, err := time.ParseDuration(t.ShutdownGrace)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("plan: [server] shutdown_grace %q is not a duration", t.ShutdownGrace)
		}
		s.ShutdownGraceSeconds = int64(d / time.Second)
	}
	if t.RouteTimeout != "" {
		d, err := time.ParseDuration(t.RouteTimeout)
		if err != nil || d <= 0 || d > 24*time.Hour {
			return nil, fmt.Errorf("plan: [server] route_timeout %q is not a duration", t.RouteTimeout)
		}
		s.RouteTimeoutSeconds = int32(d / time.Second)
	}
	return s, nil
}
