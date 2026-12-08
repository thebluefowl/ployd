// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useQuery } from "@tanstack/react-query";

import { api, call, type Build, type Environment, type Project, type Release, type Schemas } from "./api.ts";

export function useInstall() {
  return useQuery({ queryKey: ["install"], queryFn: () => call<Schemas["InstallSettings"]>(api.GET("/install")), staleTime: 300_000 });
}

export function useProject(projectId: string) {
  return useQuery({ queryKey: ["project", projectId], queryFn: () => call<Project>(api.GET("/projects/{project}", { params: { path: { project: projectId } } })) });
}

const ACTIVE = new Set(["queued", "running", "awaiting_approval"]);
export const isActive = (b: Build) => ACTIVE.has(b.status);

export function useBuilds(projectId: string) {
  return useQuery({
    queryKey: ["builds", projectId],
    queryFn: () => call<{ items: Build[] }>(api.GET("/projects/{project}/builds", { params: { path: { project: projectId }, query: { limit: 50 } } })),
    refetchInterval: (q) => (q.state.data?.items.some(isActive) ? 1500 : false),
  });
}

export function useEnvironments(projectId: string, poll = false) {
  return useQuery({
    queryKey: ["environments", projectId],
    queryFn: () => call<{ items: Environment[] }>(api.GET("/projects/{project}/environments", { params: { path: { project: projectId }, query: { limit: 200 } } })),
    refetchInterval: poll ? 1500 : false,
  });
}

export function useReleases(environmentId: string | undefined) {
  return useQuery({
    queryKey: ["releases", environmentId],
    queryFn: () => call<{ items: Release[] }>(api.GET("/environments/{environment}/releases", { params: { path: { environment: environmentId! }, query: { limit: 50 } } })),
    enabled: !!environmentId,
  });
}

export function useRelease(releaseId: string | undefined) {
  return useQuery({
    queryKey: ["release", releaseId],
    queryFn: () => call<Release>(api.GET("/releases/{release}", { params: { path: { release: releaseId! } } })),
    enabled: !!releaseId,
  });
}
