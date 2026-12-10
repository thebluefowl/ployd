// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors

import type { IncomingMessage, Server, ServerResponse } from "node:http";

declare namespace core {
  /** Pending work of this process, as /__ployd/inflight reports it. */
  interface Counts {
    /** waitUntil + requests: what the preStop hook waits on. */
    inflight: number;
    waitUntil: number;
    requests: number;
    completed: number;
    failed: number;
    draining: boolean;
  }
}

declare const core: {
  waitUntil(promise: Promise<unknown>): void;
  counts(): core.Counts;
  install(env?: NodeJS.ProcessEnv): { port: number };
  installVercelContext(): boolean;
  startInflightServer(port: number, onListening?: (server: Server) => void): void;
  handle(req: IncomingMessage, res: ServerResponse): void;
  inflightPort(env: NodeJS.ProcessEnv): number;
  DEFAULT_INFLIGHT_PORT: number;
  INFLIGHT_PATH: string;
  DRAIN_PATH: string;
};

export = core;
