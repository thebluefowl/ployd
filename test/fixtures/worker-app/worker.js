// SPDX-License-Identifier: AGPL-3.0-only
// A queue consumer with no HTTP port: it logs a heartbeat and finishes its
// current "job" on SIGTERM.
const GENERATION = "v1";

console.log(`worker-app ${GENERATION} started`);
const timer = setInterval(() => console.log(`worker-app ${GENERATION} heartbeat`), 1000);
process.on("SIGTERM", () => {
  console.log(`worker-app ${GENERATION} draining`);
  clearInterval(timer);
  setTimeout(() => process.exit(0), 500);
});
