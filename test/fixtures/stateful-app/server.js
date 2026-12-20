// SPDX-License-Identifier: AGPL-3.0-only
// A server that keeps a note on its persistent volume: /write?text=... saves
// it, /read returns it with the generation of the release that serves it.
import { createServer } from "node:http";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";

const GENERATION = "v1";
const DIR = process.env.DATA_DIR || "/data";
const FILE = `${DIR}/note.txt`;
mkdirSync(DIR, { recursive: true });

const server = createServer((req, res) => {
  const url = new URL(req.url, "http://x");
  res.setHeader("content-type", "text/plain");
  if (url.pathname === "/healthz") return void res.end("ok");
  if (url.pathname === "/write") {
    writeFileSync(FILE, url.searchParams.get("text") ?? "");
    return void res.end(`stateful-app ${GENERATION} wrote the note`);
  }
  let note = "(none)";
  try {
    note = readFileSync(FILE, "utf8");
  } catch {}
  res.end(`stateful-app ${GENERATION} note: ${note}`);
});
server.listen(Number(process.env.PORT || 3000), () => console.log(`stateful-app ${GENERATION} listening`));
process.on("SIGTERM", () => server.close(() => process.exit(0)));
