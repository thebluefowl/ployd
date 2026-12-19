// SPDX-License-Identifier: AGPL-3.0-only
// The SQLite e2e fixture (WP-21): a Node server with a SQLite file at
// DATABASE_URL (node:sqlite, no native module). POST /rows?v=x appends a row
// and answers its id; GET /rows lists them; the schema is migrate.js's.
import http from "node:http";
import { DatabaseSync } from "node:sqlite";

const file = (process.env.DATABASE_URL || "file:./app.db").replace(/^file:/, "");
const db = new DatabaseSync(file);
db.exec("PRAGMA journal_mode = WAL");
const insert = db.prepare("INSERT INTO rows (v) VALUES (?)");
const all = db.prepare("SELECT id, v FROM rows ORDER BY id");

const server = http.createServer((req, res) => {
  const u = new URL(req.url, "http://x");
  const send = (code, body) => res.writeHead(code, { "content-type": "application/json" }).end(JSON.stringify(body));
  try {
    if (u.pathname === "/healthz") return res.end("ok");
    if (u.pathname === "/" ) return res.end("Hello from the Ployd sqlite-app fixture");
    if (u.pathname === "/rows" && req.method === "POST") {
      return send(200, { id: Number(insert.run(u.searchParams.get("v") ?? "").lastInsertRowid) });
    }
    if (u.pathname === "/rows") return send(200, all.all());
    send(404, { error: "not found" });
  } catch (e) {
    send(500, { error: String(e) });
  }
});
const port = Number(process.env.PORT || 3000);
server.listen(port, () => console.log(`sqlite-app listening on ${port}`));
process.on("SIGTERM", () => server.close(() => { db.close(); process.exit(0); }));
