# @ployd/functions

A drop-in for `@vercel/functions` on Ployd. Migrating is a find-and-replace
of the import:

```ts
import { waitUntil, ipAddress, geolocation } from "@ployd/functions";
```

MIT licensed, unlike the rest of Ployd (AGPL-3.0), so apps can depend on it
freely.

## What it does

- `waitUntil(promise)` keeps the promise running after the response and
  counts it as the process's pending work. A deploy does not stop a pod
  until its pending work is done (or the termination grace period, 90 s by
  default for Next.js apps, `[server] shutdown_grace` in ployd.toml, runs
  out), and a preview only goes to sleep once nothing is pending. A rejected
  promise is logged, never thrown.
- `ipAddress(request)` is the last `X-Forwarded-For` entry: the address the
  Gateway appended from the connection it accepted.
- `geolocation(request)` is `{ country, flag }` from the `x-ployd-ip-country`
  header ployd-edge sets (country only). The header is only there when the
  operator gave ployd-edge a MaxMind-format country database (chart value
  `edge.geoip.configMap`, e.g. GeoLite2 Country or DB-IP Lite Country); with
  none, every field is `undefined`. The Gateway removes a client's own
  `x-ployd-ip-country` before it reaches the app. Today ployd-edge sets it on
  the requests it proxies (SPA rewrites); a Node.js server's requests go from
  the Gateway straight to its pods and carry no country yet.
- `inflight()` returns this process's pending work, as the pod reports it.

## Apps that keep importing @vercel/functions

Nothing to change. ployd-build adds a preload to every Node.js server image
(`NODE_OPTIONS=--require /app/.ployd/functions/index.cjs`, the files in
`preload/`), which sets the global request context
(`Symbol.for("@vercel/request-context")`) that `@vercel/functions`' `waitUntil`
hands its promise to. Both packages then share one tracker. (On Vercel, where
that context already exists, the preload leaves it alone.)

## How the pod reports pending work

The preload counts `waitUntil` tasks and HTTP requests in progress and, from
the app's first request, answers on port `PLOYD_INFLIGHT_PORT` (default 9464;
`off` turns it off):

- `GET /__ployd/inflight` → `{"inflight", "waitUntil", "requests", "completed", "failed", "draining"}`
- `POST /__ployd/drain` (from the pod itself only) marks it draining.

A stopping pod's preStop hook (ployd-operator) marks it draining, keeps
serving at least 5 s while the Gateway drops it, then polls until `inflight`
is 0 or the grace period is nearly over; only then does the app get SIGTERM.

Limits: one tracked Node process per container (a second process that serves
HTTP finds the port taken and is not counted); a long-lived request
(server-sent events, a WebSocket) counts as pending until it closes, so it
holds a stopping pod up to the grace period; setting your own `NODE_OPTIONS`
at runtime replaces the image's, so add `--require
/app/.ployd/functions/index.cjs` to it.
