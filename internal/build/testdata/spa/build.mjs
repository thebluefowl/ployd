// SPDX-License-Identifier: AGPL-3.0-only
// A dependency-free stand-in for `vite build`: writes index.html and one
// content-hashed asset to dist/, and prints a build-time env var (the
// builder must mask it in the log).
import { createHash } from "node:crypto";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";

const js = readFileSync("src/main.js");
const hash = createHash("sha256").update(js).digest("hex").slice(0, 8);
mkdirSync("dist/assets", { recursive: true });
writeFileSync(`dist/assets/main-${hash}.js`, js);
writeFileSync(
  "dist/index.html",
  `<!doctype html><title>fixture</title><div id="app">spa fixture</div><script type="module" src="/assets/main-${hash}.js"></script>\n`,
);
console.log(`secret is ${process.env.FIXTURE_SECRET ?? "unset"}`);
console.log(`built assets/main-${hash}.js`);
