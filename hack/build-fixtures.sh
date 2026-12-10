#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Installs from the committed lockfile and builds every benchmark fixture
# (WP-11), as a user's repository would be built: npm ci && npm run build
# (pnpm install --frozen-lockfile && pnpm run build for the monorepo).
# vite-react-50k's generated components are written first.
#
#   hack/build-fixtures.sh [fixture...]
set -euo pipefail
cd "$(dirname "$0")/.."

fixtures=("$@")
if [[ ${#fixtures[@]} == 0 ]]; then
  fixtures=(vite-react-50k next-standalone nestjs pnpm-monorepo next-finmo-shape)
fi

# smoke_finmo starts next-finmo-shape's standalone server and checks the
# parts later packages rely on: the public health route, a cron refused
# without CRON_SECRET and answered with it, the middleware's 401, the
# traced .pptx and a waitUntil route.
smoke_finmo() {
  local dir=$1 port=3917 base
  base=http://127.0.0.1:$port
  # Under the @ployd/functions preload, as every Ployd server image runs
  # (WP-16): waitUntil is tracked and /__ployd/inflight answers.
  local preload=$PWD/packages/functions/preload/index.cjs inflight=3918
  (cd "$dir/.next/standalone" && PORT=$port HOSTNAME=127.0.0.1 CRON_SECRET=smoke-secret \
    AGENT_API_TOKEN=smoke-agent-token PLOYD_INFLIGHT_PORT=$inflight NODE_OPTIONS="--require $preload" exec node server.js) &
  local pid=$!
  trap 'kill $pid 2>/dev/null || true' RETURN
  for _ in $(seq 1 50); do curl -fs "$base/api/health" >/dev/null && break; sleep 0.2; done
  curl -fs "$base/api/health" | grep -q '"marker"'
  [[ $(curl -s -o /dev/null -w '%{http_code}' "$base/api/cron/refresh") == 401 ]]
  curl -fs -H 'Authorization: Bearer smoke-secret' "$base/api/cron/refresh" | grep -q '"ok":true'
  [[ $(curl -s -o /dev/null -w '%{http_code}' "$base/api/dashboard/overview-01") == 401 ]]
  curl -fs -b ph_session=smoke@example.com "$base/api/analytics/board-deck" | grep -q '"zip":true'
  curl -fs -b ph_session=smoke@example.com -X POST -d '{"delayMs":0}' "$base/api/ingest/notes" | grep -q '"queued"'
  # A 3 s waitUntil task is pending on the preload's listener, then done.
  curl -fs -b ph_session=smoke@example.com -X POST -d '{"delayMs":3000}' "$base/api/ingest/notes" | grep -q '"queued"'
  curl -fs "http://127.0.0.1:$inflight/__ployd/inflight" | grep -Eq '"waitUntil":[1-9]'
  # An unmodified @vercel/functions waitUntil is tracked the same way.
  for _ in $(seq 1 50); do curl -fs "http://127.0.0.1:$inflight/__ployd/inflight" | grep -q '"inflight":0' && break; sleep 0.2; done
  curl -fs -H 'Authorization: Bearer smoke-agent-token' -X POST -d '{"delayMs":3000}' "$base/api/agent/proposals/p1/assign" | grep -q '"queued":"assign"'
  curl -fs "http://127.0.0.1:$inflight/__ployd/inflight" | grep -Eq '"waitUntil":[1-9]'
  for _ in $(seq 1 50); do curl -fs "http://127.0.0.1:$inflight/__ployd/inflight" | grep -q '"inflight":0' && break; sleep 0.2; done
  curl -fs "http://127.0.0.1:$inflight/__ployd/inflight" | grep -q '"inflight":0'
  echo "next-finmo-shape standalone server answered every smoke check"
}

for f in "${fixtures[@]}"; do
  dir=test/fixtures/$f
  echo "::group::$f"
  start=$(date +%s)
  if [[ $f == vite-react-50k ]]; then
    go run ./test/fixtures/gen/fixturegen -fixture vite-react-50k
  fi
  if [[ -f $dir/pnpm-lock.yaml ]]; then
    (cd "$dir" && pnpm install --frozen-lockfile && pnpm run build)
  else
    (cd "$dir" && npm ci --no-audit --no-fund && npm run build)
  fi
  case $f in
    vite-react-50k) ls "$dir"/dist/assets/*.js >/dev/null ;;
    pnpm-monorepo) ls "$dir"/apps/web/dist/assets/*.js >/dev/null ;;
    nestjs) test -f "$dir/dist/main.js" ;;
    next-standalone) test -f "$dir/.next/standalone/server.js" ;;
    next-finmo-shape)
      test -f "$dir/.next/standalone/server.js"
      # outputFileTracingIncludes put the .pptx into the standalone output.
      test -f "$dir/.next/standalone/lib/assets/deck-template.pptx"
      # ployd.toml's [deploy] pre runs this on the release image; with no
      # e2e sink it writes nothing and exits 0.
      (cd "$dir/.next/standalone" && node scripts/pre-deploy.mjs)
      smoke_finmo "$dir"
      ;;
  esac
  echo "::endgroup::"
  echo "$f built in $(( $(date +%s) - start ))s"
done
