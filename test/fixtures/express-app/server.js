// SPDX-License-Identifier: AGPL-3.0-only
// The Express e2e fixture (WP-13): a Node server Ployd builds into an
// image (Railpack + BuildKit) and runs. It answers on PORT (default 3000)
// with a known sentence, and /healthz for readiness.
import express from "express";

export const MESSAGE = "Hello from the Ployd express-app fixture";

const app = express();
app.get("/healthz", (_req, res) => res.type("text").send("ok"));
app.get("/", (_req, res) => res.type("html").send(`<!doctype html><title>express-app</title><p>${MESSAGE}</p>`));

const port = Number(process.env.PORT || 3000);
const server = app.listen(port, () => console.log(`express-app listening on ${port}`));
process.on("SIGTERM", () => server.close(() => process.exit(0)));
