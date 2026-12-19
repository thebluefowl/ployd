// SPDX-License-Identifier: AGPL-3.0-only
// The pre-deploy command of the SQLite e2e fixture (WP-21): creates the
// schema in the database Ployd restored (DATABASE_URL), before the app starts.
import { DatabaseSync } from "node:sqlite";

export const file = (process.env.DATABASE_URL || "file:./app.db").replace(/^file:/, "");

const db = new DatabaseSync(file);
db.exec("PRAGMA journal_mode = WAL");
db.exec("CREATE TABLE IF NOT EXISTS rows (id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT NOT NULL)");
db.close();
console.log("migrated", file);
