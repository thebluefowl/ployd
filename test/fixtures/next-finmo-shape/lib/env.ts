// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Every environment variable the app reads, by name, read at request time.
// The fixture uses only CRON_SECRET, SLACK_SIGNING_SECRET, TLDV_WEBHOOK_SECRET
// and AGENT_API_TOKEN; the rest are here so an env import has the real
// number of names to carry (.env.example lists the same 37).

export const env = {
  get AGENT_ADMIN_SLACK_IDS() {
    return process.env.AGENT_ADMIN_SLACK_IDS;
  },
  get AGENT_API_TOKEN() {
    return process.env.AGENT_API_TOKEN;
  },
  get AGENT_FALLBACK_SLACK_USER_ID() {
    return process.env.AGENT_FALLBACK_SLACK_USER_ID;
  },
  get AGENT_SLACK_CHANNEL_IDS() {
    return process.env.AGENT_SLACK_CHANNEL_IDS;
  },
  get BLOCKER_REMINDERS() {
    return process.env.BLOCKER_REMINDERS;
  },
  get BOARD_DECK_SHARED_DRIVE_ID() {
    return process.env.BOARD_DECK_SHARED_DRIVE_ID;
  },
  get CRON_SECRET() {
    return process.env.CRON_SECRET;
  },
  get GMAIL_OAUTH_CLIENT_ID() {
    return process.env.GMAIL_OAUTH_CLIENT_ID;
  },
  get GMAIL_OAUTH_CLIENT_SECRET() {
    return process.env.GMAIL_OAUTH_CLIENT_SECRET;
  },
  get GOOGLE_CLIENT_ID() {
    return process.env.GOOGLE_CLIENT_ID;
  },
  get GOOGLE_CLIENT_SECRET() {
    return process.env.GOOGLE_CLIENT_SECRET;
  },
  get GOOGLE_SHEETS_CLIENT_EMAIL() {
    return process.env.GOOGLE_SHEETS_CLIENT_EMAIL;
  },
  get GOOGLE_SHEETS_PRIVATE_KEY() {
    return process.env.GOOGLE_SHEETS_PRIVATE_KEY;
  },
  get HUBSPOT_PRIVATE_APP_TOKEN() {
    return process.env.HUBSPOT_PRIVATE_APP_TOKEN;
  },
  get KYB_PRIORITY() {
    return process.env.KYB_PRIORITY;
  },
  get KYB_REGISTER_SHEET_ID() {
    return process.env.KYB_REGISTER_SHEET_ID;
  },
  get KYB_REGISTER_TAB() {
    return process.env.KYB_REGISTER_TAB;
  },
  get KYB_RFI_AI() {
    return process.env.KYB_RFI_AI;
  },
  get KYB_RFI_MAILBOX() {
    return process.env.KYB_RFI_MAILBOX;
  },
  get MCP_ENABLED() {
    return process.env.MCP_ENABLED;
  },
  get METABASE_WEBHOOK_SECRET() {
    return process.env.METABASE_WEBHOOK_SECRET;
  },
  get NEXTAUTH_SECRET() {
    return process.env.NEXTAUTH_SECRET;
  },
  get NEXTAUTH_URL() {
    return process.env.NEXTAUTH_URL;
  },
  get REVENUE_ROLLOUT_SHEET_ID() {
    return process.env.REVENUE_ROLLOUT_SHEET_ID;
  },
  get ROUTINE_FIRE_TOKEN() {
    return process.env.ROUTINE_FIRE_TOKEN;
  },
  get ROUTINE_FIRE_URL() {
    return process.env.ROUTINE_FIRE_URL;
  },
  get SALES_TOKEN_ENCRYPTION_KEY() {
    return process.env.SALES_TOKEN_ENCRYPTION_KEY;
  },
  get SLACK_AGENT_BOT_TOKEN() {
    return process.env.SLACK_AGENT_BOT_TOKEN;
  },
  get SLACK_BOT_TOKEN() {
    return process.env.SLACK_BOT_TOKEN;
  },
  get SLACK_SIGNING_SECRET() {
    return process.env.SLACK_SIGNING_SECRET;
  },
  get TLDV_API_KEY() {
    return process.env.TLDV_API_KEY;
  },
  get TLDV_WEBHOOK_SECRET() {
    return process.env.TLDV_WEBHOOK_SECRET;
  },
  get TWILIO_API_KEY_SECRET() {
    return process.env.TWILIO_API_KEY_SECRET;
  },
  get UPDATE_SKILL() {
    return process.env.UPDATE_SKILL;
  },
  get UPSTASH_REDIS_REST_TOKEN() {
    return process.env.UPSTASH_REDIS_REST_TOKEN;
  },
  get UPSTASH_REDIS_REST_URL() {
    return process.env.UPSTASH_REDIS_REST_URL;
  },
  get VERCEL_GIT_COMMIT_SHA() {
    return process.env.VERCEL_GIT_COMMIT_SHA;
  },
};

export const ENV_NAMES = Object.keys(env) as (keyof typeof env)[];

// Which names are set (never their values).
export function configuredNames(): string[] {
  return ENV_NAMES.filter((n) => Boolean(env[n]));
}
