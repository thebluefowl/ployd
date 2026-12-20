// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"path"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/vercelimport"
)

const maxImportFile = 256 << 10

// importSources are the files an import converts: uploaded, else read from
// the repository at the production branch through the GitHub App.
func (s *Server) importSources(ctx context.Context, p db.Project, in apiv1.VercelImportInput) (vercelJSON, pkgJSON []byte, err error) {
	for _, f := range []*string{in.VercelJson, in.PackageJson, in.Dotenv} {
		if f != nil && len(*f) > maxImportFile {
			return nil, nil, errBadRequest("an uploaded file is longer than 256 KiB")
		}
	}
	read := func(up *string, name string) ([]byte, error) {
		if up != nil {
			return []byte(*up), nil
		}
		if in.FromRepo == nil || !*in.FromRepo {
			return nil, nil
		}
		b, err := s.gh.FileContent(ctx, p.RepoInstallationID, p.RepoOwner, p.RepoName, p.ProductionBranch, path.Join(p.RootDirectory, name))
		if errors.Is(err, ErrFileNotFound) {
			return nil, nil
		}
		if errors.Is(err, ErrRepoNotFound) {
			return nil, errBadRequest("the GitHub App cannot read the repository")
		}
		return b, err
	}
	if vercelJSON, err = read(in.VercelJson, "vercel.json"); err != nil {
		return nil, nil, err
	}
	if len(vercelJSON) == 0 {
		return nil, nil, errBadRequest("no vercel.json: upload one or set fromRepo for a repository that has it")
	}
	pkgJSON, err = read(in.PackageJson, "package.json")
	return vercelJSON, pkgJSON, err
}

func (s *Server) convertImport(ctx context.Context, p db.Project, in apiv1.VercelImportInput) ([]byte, []string, error) {
	v, pk, err := s.importSources(ctx, p, in)
	if err != nil {
		return nil, nil, err
	}
	out, warnings, err := vercelimport.Convert(v, pk)
	if err != nil {
		return nil, nil, errBadRequest(err.Error())
	}
	return out, warnings, nil
}

// PreviewVercelImport implements POST /projects/{project}/import/vercel/preview.
func (s *Server) PreviewVercelImport(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	p := *targetFrom(r).Project
	var in apiv1.PreviewVercelImportJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	out, warnings, err := s.convertImport(ctx, p, in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	res := apiv1.VercelImportPreview{PloydToml: string(out), Warnings: append([]string{}, warnings...),
		EnvKeys: []string{}, SkippedEnvKeys: []string{}}
	if in.Dotenv != nil {
		pairs, err := parseDotenv(*in.Dotenv)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		kept, _ := vercelimport.DropSystem(pairs)
		for _, kv := range kept {
			res.EnvKeys = append(res.EnvKeys, kv.Key)
		}
		keep := map[string]bool{}
		for _, k := range res.EnvKeys {
			keep[k] = true
		}
		for _, kv := range pairs {
			if !keep[kv.Key] {
				res.SkippedEnvKeys = append(res.SkippedEnvKeys, kv.Key)
			}
		}
	}
	if cur, err := s.gh.FileContent(ctx, p.RepoInstallationID, p.RepoOwner, p.RepoName, p.ProductionBranch,
		path.Join(p.RootDirectory, "ployd.toml")); err == nil {
		res.Current = new(string(cur))
	}
	writeJSON(w, http.StatusOK, res)
}

// ImportVercelEnvVars implements POST /projects/{project}/import/vercel/env-vars.
func (s *Server) ImportVercelEnvVars(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	var in apiv1.ImportVercelEnvVarsJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	pairs, err := parseDotenv(in.Dotenv)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	pairs, warnings := vercelimport.DropSystem(pairs)
	scope, kind := "production", "runtime"
	if in.Scope != nil {
		scope = *in.Scope
	}
	if in.Kind != nil {
		kind = string(*in.Kind)
	}
	res, err := s.importEnv(r.Context(), *targetFrom(r).Project, pairs, scope, kind, in.Overwrite != nil && *in.Overwrite)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		envImportResult
		Warnings []string `json:"warnings"`
	}{res, append([]string{}, warnings...)})
}

// OpenVercelImportPullRequest implements POST /projects/{project}/import/vercel/pull-request.
func (s *Server) OpenVercelImportPullRequest(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := *targetFrom(r).Project
	var in apiv1.OpenVercelImportPullRequestJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	out, warnings, err := s.convertImport(ctx, p, in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !p.GithubWriteAccess {
		s.fail(w, r, &apiError{http.StatusForbidden, "github_write_disabled",
			"turn on the project's GitHub write access to let Ployd open a pull request"})
		return
	}
	body := "Converted from vercel.json by the Ployd Vercel import. Review before merging."
	for _, wn := range warnings {
		body += "\n- " + wn
	}
	pr, err := s.gh.OpenPullRequest(ctx, p.RepoInstallationID, p.RepoOwner, p.RepoName, PullRequestSpec{
		Base: p.ProductionBranch, Branch: "ployd/import-vercel", Path: path.Join(p.RootDirectory, "ployd.toml"),
		Content: out, Message: "Add ployd.toml (Vercel import)", Title: "Add ployd.toml (Vercel import)", Body: body,
	})
	if errors.Is(err, ErrRepoNotFound) {
		s.fail(w, r, errBadRequest("the GitHub App cannot write to the repository"))
		return
	}
	if err != nil {
		s.log.Error("vercel import pull request", "project", p.ID, "err", err)
		writeError(w, http.StatusBadGateway, "github_error", "GitHub refused the pull request; the App needs Contents and Pull requests write permissions")
		return
	}
	s.audit(ctx, s.store.Repos, c, p.TeamID, "project.vercel_import_pr", "project", p.ID, map[string]any{"pullRequest": pr.Number})
	writeJSON(w, http.StatusCreated, map[string]any{"number": pr.Number, "url": pr.URL, "branch": pr.Branch})
}
