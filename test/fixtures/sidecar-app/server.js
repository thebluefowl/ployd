// SPDX-License-Identifier: AGPL-3.0-only
// A server whose pod has an nginx sidecar: /via-sidecar fetches the sidecar's
// home page over localhost.
import { createServer } from "node:http";

const GENERATION = "v1";
const SIDECAR = "http://127.0.0.1:8080/";

const server = createServer(async (req, res) => {
  res.setHeader("content-type", "text/plain");
  if (req.url === "/healthz") return void res.end("ok");
  if (req.url === "/via-sidecar") {
    try {
      const r = await fetch(SIDECAR);
      return void res.end(`sidecar-app ${GENERATION} reached the sidecar: ${r.status} ${await r.text()}`);
    } catch (e) {
      res.statusCode = 502;
      return void res.end(`sidecar-app ${GENERATION} cannot reach the sidecar: ${e}`);
    }
  }
  res.end(`sidecar-app ${GENERATION}`);
});
server.listen(Number(process.env.PORT || 3000), () => console.log(`sidecar-app ${GENERATION} listening`));
process.on("SIGTERM", () => server.close(() => process.exit(0)));
