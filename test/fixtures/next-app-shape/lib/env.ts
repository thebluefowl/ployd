// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Every environment variable the app reads, by name, read at request time.
// The fixture uses only CRON_SECRET, CHAT_SIGNING_SECRET, WEBHOOK_SECRET and
// INTEGRATION_API_TOKEN; the rest are here so an env import has a realistic
// number of names to carry (.env.example lists the same 37).

export const env = {
  get APP_SETTING_01() {
    return process.env.APP_SETTING_01;
  },
  get APP_SETTING_02() {
    return process.env.APP_SETTING_02;
  },
  get APP_SETTING_03() {
    return process.env.APP_SETTING_03;
  },
  get APP_SETTING_04() {
    return process.env.APP_SETTING_04;
  },
  get APP_SETTING_05() {
    return process.env.APP_SETTING_05;
  },
  get APP_SETTING_06() {
    return process.env.APP_SETTING_06;
  },
  get APP_SETTING_07() {
    return process.env.APP_SETTING_07;
  },
  get APP_SETTING_08() {
    return process.env.APP_SETTING_08;
  },
  get APP_SETTING_09() {
    return process.env.APP_SETTING_09;
  },
  get APP_SETTING_10() {
    return process.env.APP_SETTING_10;
  },
  get APP_SETTING_11() {
    return process.env.APP_SETTING_11;
  },
  get APP_SETTING_12() {
    return process.env.APP_SETTING_12;
  },
  get APP_SETTING_13() {
    return process.env.APP_SETTING_13;
  },
  get APP_SETTING_14() {
    return process.env.APP_SETTING_14;
  },
  get APP_SETTING_15() {
    return process.env.APP_SETTING_15;
  },
  get APP_SETTING_16() {
    return process.env.APP_SETTING_16;
  },
  get APP_SETTING_17() {
    return process.env.APP_SETTING_17;
  },
  get APP_SETTING_18() {
    return process.env.APP_SETTING_18;
  },
  get APP_SETTING_19() {
    return process.env.APP_SETTING_19;
  },
  get APP_SETTING_20() {
    return process.env.APP_SETTING_20;
  },
  get AUTH_CLIENT_ID() {
    return process.env.AUTH_CLIENT_ID;
  },
  get AUTH_CLIENT_SECRET() {
    return process.env.AUTH_CLIENT_SECRET;
  },
  get AUTH_SECRET() {
    return process.env.AUTH_SECRET;
  },
  get AUTH_URL() {
    return process.env.AUTH_URL;
  },
  get CACHE_REST_TOKEN() {
    return process.env.CACHE_REST_TOKEN;
  },
  get CACHE_REST_URL() {
    return process.env.CACHE_REST_URL;
  },
  get CHAT_BOT_TOKEN() {
    return process.env.CHAT_BOT_TOKEN;
  },
  get CHAT_SIGNING_SECRET() {
    return process.env.CHAT_SIGNING_SECRET;
  },
  get CRM_API_TOKEN() {
    return process.env.CRM_API_TOKEN;
  },
  get CRON_SECRET() {
    return process.env.CRON_SECRET;
  },
  get INTEGRATION_API_TOKEN() {
    return process.env.INTEGRATION_API_TOKEN;
  },
  get MAIL_CLIENT_ID() {
    return process.env.MAIL_CLIENT_ID;
  },
  get MAIL_CLIENT_SECRET() {
    return process.env.MAIL_CLIENT_SECRET;
  },
  get STORAGE_ACCESS_KEY() {
    return process.env.STORAGE_ACCESS_KEY;
  },
  get STORAGE_BUCKET() {
    return process.env.STORAGE_BUCKET;
  },
  get STORAGE_SECRET_KEY() {
    return process.env.STORAGE_SECRET_KEY;
  },
  get WEBHOOK_SECRET() {
    return process.env.WEBHOOK_SECRET;
  },
};

export const ENV_NAMES = Object.keys(env) as (keyof typeof env)[];

// Which names are set (never their values).
export function configuredNames(): string[] {
  return ENV_NAMES.filter((n) => Boolean(env[n]));
}
