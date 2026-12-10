// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors

/**
 * @ployd/functions: a drop-in for @vercel/functions on Ployd. Migrating is a
 * find-and-replace of the import; apps that keep importing
 * @vercel/functions work too, because the preload ployd-build adds to every
 * server image provides the request context that package reads.
 *
 * - `waitUntil` keeps a promise alive after the response and counts it as
 *   the pod's pending work: a deploy (preStop hook) and a preview going to
 *   sleep wait until it settles, up to the termination grace period.
 * - `ipAddress` reads the client address the Gateway appended to
 *   X-Forwarded-For.
 * - `geolocation` reads the country ployd-edge looked up (country only).
 */
import core from "../preload/core.cjs";

export type Counts = core.Counts;

/** A request, or anything with request-like headers. */
export interface HeadersLike {
  get(name: string): string | null | undefined;
}
export type RequestLike = { headers: HeadersLike } | HeadersLike;

/** Where ployd-edge puts the client's country (ISO 3166-1 alpha-2). */
export const COUNTRY_HEADER_NAME = "x-ployd-ip-country";
export const FORWARDED_FOR_HEADER_NAME = "x-forwarded-for";

/** Same shape as @vercel/functions' Geo; Ployd fills in country only. */
export interface Geo {
  city?: string;
  country?: string;
  flag?: string;
  region?: string;
  countryRegion?: string;
  latitude?: string;
  longitude?: string;
  postalCode?: string;
}

/**
 * Extends the request's lifetime: the promise runs on after the response
 * and the pod is not stopped (deploy, preview sleep) until it settles or
 * the grace period ends. Rejections are logged, not thrown.
 */
export function waitUntil(promise: Promise<unknown>): void {
  core.waitUntil(promise);
}

/** This process's pending work (what /__ployd/inflight answers). */
export function inflight(): Counts {
  return core.counts();
}

function headersOf(input: RequestLike): HeadersLike {
  if ("headers" in input && input.headers && typeof input.headers.get === "function") return input.headers;
  return input as HeadersLike;
}

function header(h: HeadersLike, name: string): string | undefined {
  const v = h.get(name);
  return v === null || v === undefined || v === "" ? undefined : v;
}

/**
 * The client's IP address: the last X-Forwarded-For entry, the one the
 * Gateway (Envoy) appended from the connection it accepted. Entries before
 * it are whatever the client sent and are not trusted.
 */
export function ipAddress(input: RequestLike): string | undefined {
  const xff = header(headersOf(input), FORWARDED_FOR_HEADER_NAME);
  if (!xff) return undefined;
  const parts = xff.split(",").map((p) => p.trim()).filter((p) => p !== "");
  return parts.at(-1);
}

const FLAG_BASE = 127397;

function flagOf(country: string | undefined): string | undefined {
  if (!country || !/^[A-Z]{2}$/.test(country)) return undefined;
  return String.fromCodePoint(...[...country].map((c) => FLAG_BASE + c.charCodeAt(0)));
}

/**
 * The client's location as ployd-edge resolved it from its GeoIP database
 * (country only; every field is undefined when the edge has no database).
 */
export function geolocation(input: RequestLike): Geo {
  const country = header(headersOf(input), COUNTRY_HEADER_NAME)?.toUpperCase();
  return { country, flag: flagOf(country) };
}
