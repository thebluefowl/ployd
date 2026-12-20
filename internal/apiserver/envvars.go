// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/vercelimport"
)

var envKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// maxEnvValue bounds one value (64 KiB).
const maxEnvValue = 64 << 10

// checkEnvVar validates a key, kind and scope: production, preview (every
// preview) or branch:<name> (the previews of one branch, which wins over
// preview for them; WP-18 d). runtime_public needs the project's
// runtimePublicEnv (UC3).
func checkEnvVar(p db.Project, key, kind, scope, value string) error {
	if !envKeyRE.MatchString(key) {
		return errBadRequest("invalid key " + key + ": letters, digits and _, not starting with a digit")
	}
	if strings.HasPrefix(strings.ToUpper(key), "PLOYD_") {
		return errBadRequest("keys starting with PLOYD_ are reserved")
	}
	switch kind {
	case "build", "runtime":
	case "runtime_public":
		if !p.RuntimePublicEnv {
			return errBadRequest("runtime_public variables need the project's runtimePublicEnv setting")
		}
	default:
		return errBadRequest("kind must be build, runtime or runtime_public")
	}
	if err := checkScope(scope); err != nil {
		return err
	}
	if len(value) > maxEnvValue {
		return errBadRequest("value is longer than 64 KiB")
	}
	return nil
}

// checkExternal validates an env var that references an External Secrets
// Operator store: runtime only (builds do not read ESO), and only a store
// the platform admin allowed.
func (s *Server) checkExternal(ctx context.Context, ext apiv1.ExternalSecretRef, kind string) error {
	if kind != "runtime" {
		return errBadRequest("an external secret must be a runtime variable")
	}
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		return err
	}
	if !slices.Contains(info.ExternalStores, ext.Store) {
		return errBadRequest("store " + ext.Store + " is not allowed; ask a platform admin to add it to PloydConfig spec.externalSecrets.allowedStores")
	}
	if ext.Key == "" || len(ext.Key) > 1024 || (ext.Property != nil && len(*ext.Property) > 256) {
		return errBadRequest("external key is required (at most 1024 bytes) and property at most 256")
	}
	return nil
}

func externalVar(ext apiv1.ExternalSecretRef) db.EnvVar {
	return db.EnvVar{Source: db.SourceExternal, ExtStore: &ext.Store, ExtKey: &ext.Key, ExtProperty: ext.Property}
}

// maxBranchName bounds a branch:<name> scope (git allows much longer
// names; 255 is GitHub's practical limit).
const maxBranchName = 255

func checkScope(scope string) error {
	if scope == "production" || scope == "preview" {
		return nil
	}
	b, ok := strings.CutPrefix(scope, "branch:")
	if !ok {
		return errBadRequest("scope must be production, preview or branch:<name>")
	}
	if b == "" || len(b) > maxBranchName || strings.ContainsAny(b, " \t\r\n~^:?*[\\") ||
		strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.Contains(b, "..") {
		return errBadRequest("branch:" + b + " does not name a valid branch")
	}
	return nil
}

// ListEnvVars implements GET /projects/{project}/env-vars. Values are never
// returned (reading one is break-glass, Phase 2).
func (s *Server) ListEnvVars(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId, params apiv1.ListEnvVarsParams) {
	p := *targetFrom(r).Project
	vs, err := s.store.EnvVars.ListByProject(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []apiv1.EnvVar{}
	for _, v := range vs {
		if params.Scope != nil && *params.Scope != v.Scope {
			continue
		}
		out = append(out, envVarToAPI(v, p))
	}
	// missing lists keys ployd.toml declares but nobody set; the API does
	// not read the repository's ployd.toml in Phase 1.
	writeJSON(w, http.StatusOK, struct {
		Items   []apiv1.EnvVar `json:"items"`
		Missing []string       `json:"missing"`
	}{out, []string{}})
}

// CreateEnvVar implements POST /projects/{project}/env-vars.
func (s *Server) CreateEnvVar(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := *targetFrom(r).Project
	var in apiv1.CreateEnvVarJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if (in.Value == nil) == (in.External == nil) {
		s.fail(w, r, errBadRequest("set exactly one of value and external"))
		return
	}
	nv := db.EnvVar{ProjectID: p.ID, Key: in.Key, Kind: string(in.Kind), Scope: in.Scope, UpdatedBy: optString(c.ActorID())}
	if in.External != nil {
		e := externalVar(*in.External)
		nv.Source, nv.ExtStore, nv.ExtKey, nv.ExtProperty = e.Source, e.ExtStore, e.ExtKey, e.ExtProperty
	} else {
		nv.Value = *in.Value
	}
	err := checkEnvVar(p, in.Key, string(in.Kind), in.Scope, nv.Value)
	if err == nil && in.External != nil {
		err = s.checkExternal(ctx, *in.External, string(in.Kind))
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var v db.EnvVar
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		v, err = rp.EnvVars.Create(ctx, nv)
		if errors.Is(err, db.ErrConflict) {
			return errConflict("conflict", in.Key+" is already set for "+in.Scope)
		}
		if err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "env_var.create", "env_var", v.ID,
			map[string]any{"key": v.Key, "scope": v.Scope, "kind": v.Kind, "source": v.Source})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, envVarToAPI(v, p))
}

// GetEnvVar implements GET /env-vars/{envVar} (without the value).
func (s *Server) GetEnvVar(w http.ResponseWriter, r *http.Request, _ string) {
	t := targetFrom(r)
	writeJSON(w, http.StatusOK, envVarToAPI(*t.EnvVar, *t.Project))
}

// UpdateEnvVar implements PATCH /env-vars/{envVar}.
func (s *Server) UpdateEnvVar(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.UpdateEnvVarJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	var v db.EnvVar
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		cur, err := rp.EnvVars.GetWithValue(ctx, t.EnvVar.ID)
		if err != nil {
			return err
		}
		value, kind := cur.Value, cur.Kind
		if in.Value != nil {
			value = *in.Value
		}
		if in.Kind != nil {
			kind = string(*in.Kind)
		}
		if err := checkEnvVar(*t.Project, cur.Key, kind, cur.Scope, value); err != nil {
			return err
		}
		switch {
		case in.External != nil && in.Value != nil:
			return errBadRequest("set at most one of value and external")
		case in.External != nil:
			if err := s.checkExternal(ctx, *in.External, kind); err != nil {
				return err
			}
			e := externalVar(*in.External)
			e.Kind = kind
			v, err = rp.EnvVars.UpdateExternal(ctx, cur.ID, e, optString(c.ActorID()))
		case cur.Source == db.SourceExternal && in.Value == nil:
			return errBadRequest("an external variable changes only with a new external or a value")
		default:
			v, err = rp.EnvVars.Update(ctx, cur.ID, value, kind, optString(c.ActorID()))
		}
		if err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "env_var.update", "env_var", v.ID,
			map[string]any{"key": v.Key, "scope": v.Scope, "kind": v.Kind, "source": v.Source, "valueChanged": in.Value != nil})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, envVarToAPI(v, *t.Project))
}

// DeleteEnvVar implements DELETE /env-vars/{envVar}.
func (s *Server) DeleteEnvVar(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.EnvVars.Delete(ctx, t.EnvVar.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "env_var.delete", "env_var", t.EnvVar.ID,
			map[string]any{"key": t.EnvVar.Key, "scope": t.EnvVar.Scope})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ImportEnvVars implements POST /projects/{project}/env-vars/import from
// the contents of a .env file.
func (s *Server) ImportEnvVars(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	var in apiv1.ImportEnvVarsJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	pairs, err := parseDotenv(in.Dotenv)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	res, err := s.importEnv(r.Context(), *targetFrom(r).Project, pairs, in.Scope, string(in.Kind), in.Overwrite != nil && *in.Overwrite)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// parseDotenv parses a .env upload (at most 256 KiB).
func parseDotenv(src string) ([]vercelimport.Pair, error) {
	if len(src) > 262144 {
		return nil, errBadRequest("dotenv is longer than 256 KiB")
	}
	pairs, err := vercelimport.ParseDotenv(src)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	return pairs, nil
}

type envImportResult struct {
	Created []string `json:"created"`
	Updated []string `json:"updated"`
	Skipped []string `json:"skipped"`
}

// importEnv creates (or with overwrite updates) pairs in one scope, in one
// transaction, and audits the keys, never the values.
func (s *Server) importEnv(ctx context.Context, p db.Project, pairs []vercelimport.Pair, scope, kind string, overwrite bool) (envImportResult, error) {
	c, _ := CallerFrom(ctx)
	for _, kv := range pairs {
		if err := checkEnvVar(p, kv.Key, kind, scope, kv.Value); err != nil {
			return envImportResult{}, err
		}
	}
	res := envImportResult{[]string{}, []string{}, []string{}}
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		existing, err := rp.EnvVars.ListByProject(ctx, p.ID)
		if err != nil {
			return err
		}
		byKey := map[string]db.EnvVar{}
		for _, v := range existing {
			if v.Scope == scope {
				byKey[v.Key] = v
			}
		}
		for _, kv := range pairs {
			cur, ok := byKey[kv.Key]
			switch {
			case !ok:
				if _, err := rp.EnvVars.Create(ctx, db.EnvVar{ProjectID: p.ID, Key: kv.Key, Kind: kind,
					Scope: scope, Value: kv.Value, UpdatedBy: optString(c.ActorID())}); err != nil {
					return err
				}
				res.Created = append(res.Created, kv.Key)
			case overwrite:
				if _, err := rp.EnvVars.Update(ctx, cur.ID, kv.Value, kind, optString(c.ActorID())); err != nil {
					return err
				}
				res.Updated = append(res.Updated, kv.Key)
			default:
				res.Skipped = append(res.Skipped, kv.Key)
			}
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "env_var.import", "project", p.ID,
			map[string]any{"scope": scope, "created": res.Created, "updated": res.Updated})
	})
	return res, err
}
