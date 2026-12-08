// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import assert from "node:assert/strict";
import { test } from "node:test";

import { createClient, type Schemas } from "./index.ts";

test("calls the API with typed paths", async () => {
  const seen: string[] = [];
  const project: Schemas["Project"] = {
    id: "prj_01jf3v9a2b4c6d8e0f2g4h6j8k",
    teamId: "team_01jf3v8k2m4n6p8r0s2t4v6x8z",
    slug: "web",
    name: "Web",
    repo: { owner: "acme", name: "web", installationId: 1001 },
    productionBranch: "main",
    rootDirectory: ".",
    preview: { mode: "pr" },
    autoDeployPaused: false,
    runtimePublicEnv: false,
    protection: { previews: true, production: false },
    runtimeMemoryMiB: 512,
    buildMemoryMiB: 4096,
    productionUrl: "https://web.apps.acme.com",
    definedInRepo: [],
    createdAt: "2026-12-08T10:00:00Z",
  };
  const client = createClient({
    baseUrl: "http://ployd.test/api/v1",
    fetch: async (req: Request) => {
      seen.push(`${req.method} ${new URL(req.url).pathname}`);
      return new Response(JSON.stringify(project), { headers: { "content-type": "application/json" } });
    },
  });
  const { data } = await client.GET("/projects/{project}", { params: { path: { project: project.id } } });
  assert.equal(data?.slug, "web");
  assert.deepEqual(seen, [`GET /api/v1/projects/${project.id}`]);
});
