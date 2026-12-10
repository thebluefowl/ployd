// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"bufio"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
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
	if err := checkEnvVar(p, in.Key, string(in.Kind), in.Scope, in.Value); err != nil {
		s.fail(w, r, err)
		return
	}
	var v db.EnvVar
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		v, err = rp.EnvVars.Create(ctx, db.EnvVar{ProjectID: p.ID, Key: in.Key, Kind: string(in.Kind), Scope: in.Scope,
			Value: in.Value, UpdatedBy: optString(c.ActorID())})
		if errors.Is(err, db.ErrConflict) {
			return errConflict("conflict", in.Key+" is already set for "+in.Scope)
		}
		if err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "env_var.create", "env_var", v.ID,
			map[string]any{"key": v.Key, "scope": v.Scope, "kind": v.Kind})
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
		if v, err = rp.EnvVars.Update(ctx, cur.ID, value, kind, optString(c.ActorID())); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "env_var.update", "env_var", v.ID,
			map[string]any{"key": v.Key, "scope": v.Scope, "kind": v.Kind, "valueChanged": in.Value != nil})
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
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := *targetFrom(r).Project
	var in apiv1.ImportEnvVarsJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if len(in.Dotenv) > 262144 {
		s.fail(w, r, errBadRequest("dotenv is longer than 256 KiB"))
		return
	}
	pairs, err := parseDotenv(in.Dotenv)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, kv := range pairs {
		if err := checkEnvVar(p, kv[0], string(in.Kind), in.Scope, kv[1]); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	overwrite := in.Overwrite != nil && *in.Overwrite
	res := struct {
		Created []string `json:"created"`
		Updated []string `json:"updated"`
		Skipped []string `json:"skipped"`
	}{[]string{}, []string{}, []string{}}
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		existing, err := rp.EnvVars.ListByProject(ctx, p.ID)
		if err != nil {
			return err
		}
		byKey := map[string]db.EnvVar{}
		for _, v := range existing {
			if v.Scope == in.Scope {
				byKey[v.Key] = v
			}
		}
		for _, kv := range pairs {
			cur, ok := byKey[kv[0]]
			switch {
			case !ok:
				if _, err := rp.EnvVars.Create(ctx, db.EnvVar{ProjectID: p.ID, Key: kv[0], Kind: string(in.Kind),
					Scope: in.Scope, Value: kv[1], UpdatedBy: optString(c.ActorID())}); err != nil {
					return err
				}
				res.Created = append(res.Created, kv[0])
			case overwrite:
				if _, err := rp.EnvVars.Update(ctx, cur.ID, kv[1], string(in.Kind), optString(c.ActorID())); err != nil {
					return err
				}
				res.Updated = append(res.Updated, kv[0])
			default:
				res.Skipped = append(res.Skipped, kv[0])
			}
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "env_var.import", "project", p.ID,
			map[string]any{"scope": in.Scope, "created": res.Created, "updated": res.Updated})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// parseDotenv reads KEY=VALUE lines: blank lines and # comments are
// skipped, `export ` is allowed, double-quoted values understand \n, \t,
// \" and \\, single-quoted values are literal, an unquoted value ends at
// " #". A later duplicate key wins.
func parseDotenv(src string) ([][2]string, error) {
	var out [][2]string
	idx := map[string]int{}
	sc := bufio.NewScanner(strings.NewReader(src))
	sc.Buffer(make([]byte, 0, 64*1024), 300*1024)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || !envKeyRE.MatchString(key) {
			return nil, errBadRequest("line " + strconv.Itoa(n) + " is not KEY=VALUE")
		}
		val, err := dotenvValue(strings.TrimSpace(val))
		if err != nil {
			return nil, errBadRequest("line " + strconv.Itoa(n) + ": " + err.Error())
		}
		if i, dup := idx[key]; dup {
			out[i][1] = val
			continue
		}
		idx[key] = len(out)
		out = append(out, [2]string{key, val})
	}
	if err := sc.Err(); err != nil {
		return nil, errBadRequest("cannot read dotenv: " + err.Error())
	}
	return out, nil
}

// dotenvValue reads one value: quoted (then anything after the closing
// quote must be a comment) or bare (ending at " #").
func dotenvValue(val string) (string, error) {
	if val == "" || (val[0] != '"' && val[0] != '\'') {
		if i := strings.Index(val, " #"); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		return val, nil
	}
	q := val[0]
	var b strings.Builder
	for i := 1; i < len(val); i++ {
		c := val[i]
		switch {
		case c == q:
			rest := strings.TrimSpace(val[i+1:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return "", errors.New("text after the closing quote")
			}
			return b.String(), nil
		case c == '\\' && q == '"' && i+1 < len(val):
			i++
			switch val[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(val[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", errors.New("unterminated quote")
}
