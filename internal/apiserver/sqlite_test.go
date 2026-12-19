// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"net/http"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
)

// WP-21: the database project setting, the restore endpoint and the size
// warning.
func TestSQLiteSettingAndRestore(t *testing.T) {
	e := newPreviewEnv(t)
	prod, _ := e.store.Environments.GetProduction(e.ctx, e.p.Id)
	at := map[string]any{"timestamp": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}
	if code, body := e.alice.do("POST", "/environments/"+prod.ID+"/database/restore", at, nil); code != http.StatusConflict {
		t.Fatalf("restore without a database: %d %s", code, body)
	}

	queued := e.count(`SELECT count(*) FROM outbox WHERE kind = 'environment' AND object_id = $1`, prod.ID)
	var got apiv1.Project
	if code, body := e.alice.do("PATCH", "/projects/"+e.p.Id, map[string]any{"database": "sqlite", "databaseSeedPreviews": true}, &got); code != http.StatusOK ||
		*got.Database != apiv1.ProjectDatabaseSqlite || !*got.DatabaseSeedPreviews {
		t.Fatalf("set database: %d %s", code, body)
	}
	if e.count(`SELECT count(*) FROM outbox WHERE kind = 'environment' AND object_id = $1`, prod.ID) <= queued {
		t.Fatal("the production environment is projected again (its CR carries the database)")
	}

	if code, body := e.bob.do("POST", "/environments/"+prod.ID+"/database/restore", at, nil); code != http.StatusForbidden {
		t.Fatalf("a developer cannot restore production: %d %s", code, body)
	}
	future := map[string]any{"timestamp": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	if code, _ := e.alice.do("POST", "/environments/"+prod.ID+"/database/restore", future, nil); code != http.StatusBadRequest {
		t.Fatalf("restore to the future: %d", code)
	}
	var env apiv1.Environment
	if code, body := e.alice.do("POST", "/environments/"+prod.ID+"/database/restore", at, &env); code != http.StatusAccepted {
		t.Fatalf("restore: %d %s", code, body)
	}
	row, _ := e.store.Environments.Get(e.ctx, prod.ID)
	if row.DBRestoreTo == nil || row.DBRestoreApplied {
		t.Fatalf("restore not recorded: %+v", row)
	}

	// 250 MB: a warning.
	if _, err := e.store.Pool.Exec(e.ctx, `UPDATE environments SET db_size_bytes = $2 WHERE id = $1`, prod.ID, int64(300<<20)); err != nil {
		t.Fatal(err)
	}
	e.alice.do("GET", "/environments/"+prod.ID, nil, &env)
	if env.Database == nil || *env.Database.SizeBytes != 300<<20 || env.Database.Warning == nil {
		t.Fatalf("size warning: %+v", env.Database)
	}
	if _, err := e.store.Pool.Exec(e.ctx, `UPDATE environments SET db_size_bytes = $2 WHERE id = $1`, prod.ID, int64(10<<20)); err != nil {
		t.Fatal(err)
	}
	env = apiv1.Environment{} // decoding leaves fields the response omits
	e.alice.do("GET", "/environments/"+prod.ID, nil, &env)
	if env.Database == nil || env.Database.Warning != nil {
		t.Fatalf("no warning under 250 MB: %+v", env.Database)
	}
}
