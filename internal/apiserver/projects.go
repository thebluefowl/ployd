// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
)

var (
	slugRE       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	previewLabel = regexp.MustCompile(`-pr-[0-9]+$`)
	// reservedSlugs are hostname labels Ployd keeps for itself.
	reservedSlugs = []string{"api", "www", "ployd", "admin", "dashboard", "preview", "previews", "static", "assets"}
)

// slugify turns a project name into a slug candidate.
func slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	return s
}

// checkSlug refuses a slug that is not a valid, free hostname label.
func checkSlug(slug string) error {
	if !slugRE.MatchString(slug) {
		return errBadRequest("slug must be 1-40 lowercase letters, digits or dashes, not starting or ending with a dash")
	}
	if previewLabel.MatchString(slug) || slices.Contains(reservedSlugs, slug) {
		return &apiError{http.StatusBadRequest, "hostname_reserved", "the slug " + slug + " is reserved"}
	}
	return nil
}

// checkRoot refuses a rootDirectory outside the repository.
func checkRoot(root string) error {
	if strings.HasPrefix(root, "/") || slices.Contains(strings.Split(root, "/"), "..") {
		return errBadRequest("rootDirectory must be a relative path inside the repository")
	}
	return nil
}

// Memory bounds: the OpenAPI minimums, and a ceiling that keeps the value
// in the integer column (and a sane resource request).
const (
	minRuntimeMiB, minBuildMiB, maxMemoryMiB = 128, 1024, 1 << 20
)

func errBadMemory(field string, lo int) error {
	return errBadRequest(field + " must be between " + strconv.Itoa(lo) + " and " + strconv.Itoa(maxMemoryMiB))
}

func errRepoNotReadable(msg string) error {
	return &apiError{http.StatusForbidden, "repo_not_readable", msg}
}

// checkRepoAccess asks GitHub, through the App, whether the caller can
// read the repository: the installation must see it, and the caller's
// GitHub account must have at least read permission on it.
func (s *Server) checkRepoAccess(ctx context.Context, c *Caller, repo apiv1.Repo) (GitHubRepo, error) {
	login := deref(c.User.GithubLogin)
	if login == "" {
		return GitHubRepo{}, errRepoNotReadable("the caller has no GitHub account to check repository access with")
	}
	gr, err := s.gh.Repo(ctx, repo.InstallationId, repo.Owner, repo.Name)
	if errors.Is(err, ErrRepoNotFound) {
		return GitHubRepo{}, errRepoNotReadable("the GitHub App cannot see " + repo.Owner + "/" + repo.Name)
	}
	if err != nil {
		return GitHubRepo{}, err
	}
	perm, err := s.gh.Permission(ctx, repo.InstallationId, repo.Owner, repo.Name, login)
	if err != nil {
		return GitHubRepo{}, err
	}
	switch perm {
	case "admin", "maintain", "write", "triage", "read":
		return gr, nil
	}
	return GitHubRepo{}, errRepoNotReadable(login + " cannot read " + repo.Owner + "/" + repo.Name + " on GitHub")
}

func (s *Server) projectOut(ctx context.Context, p db.Project) (apiv1.Project, error) {
	e, err := s.store.Environments.GetProduction(ctx, p.ID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return apiv1.Project{}, err
	}
	return projectToAPI(p, e.Hostname), nil
}

func (s *Server) writeProject(w http.ResponseWriter, r *http.Request, status int, p db.Project) {
	out, err := s.projectOut(r.Context(), p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, status, out)
}

// canReadRepo reports whether the caller's GitHub account has at least
// read permission on the repository (the check createProject makes).
func (s *Server) canReadRepo(ctx context.Context, login string, installation int64, gr GitHubRepo) (bool, error) {
	perm, err := s.gh.Permission(ctx, installation, gr.Owner, gr.Name, login)
	if err != nil {
		return false, err
	}
	switch perm {
	case "admin", "maintain", "write", "triage", "read":
		return true, nil
	}
	return false, nil
}

// maxInstallationProbes bounds the repository permission checks made to
// decide whether an installation is shown to the caller.
const maxInstallationProbes = 25

// ListGithubInstallations implements GET /github/installations: only the
// installations in which the caller's GitHub account can read a repository
// (or that are the account's own).
func (s *Server) ListGithubInstallations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	login := deref(c.User.GithubLogin)
	ins, err := s.gh.ListInstallations(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []apiv1.GithubInstallation{}
	for _, in := range ins {
		visible := login != "" && strings.EqualFold(in.Account, login)
		if !visible && login != "" {
			repos, err := s.gh.ListRepos(ctx, in.ID)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			for i, gr := range repos {
				if i >= maxInstallationProbes {
					break
				}
				if visible, err = s.canReadRepo(ctx, login, in.ID, gr); err != nil {
					s.fail(w, r, err)
					return
				}
				if visible {
					break
				}
			}
		}
		if !visible {
			continue
		}
		t := apiv1.GithubInstallationAccountType(in.AccountType)
		if t != "Organization" {
			t = "User"
		}
		out = append(out, apiv1.GithubInstallation{Id: in.ID, Account: in.Account, AccountType: t})
	}
	_, installURL, err := s.gh.App(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Items      []apiv1.GithubInstallation `json:"items"`
		InstallURL string                     `json:"installUrl"`
	}{out, installURL})
}

// ListGithubRepositories implements GET
// /github/installations/{installation}/repositories: the repositories the
// caller's GitHub account can read. The cursor is an offset into the
// installation's matching repositories, by name.
func (s *Server) ListGithubRepositories(w http.ResponseWriter, r *http.Request, installation int64, params apiv1.ListGithubRepositoriesParams) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	login := deref(c.User.GithubLogin)
	repos, err := s.gh.ListRepos(ctx, installation)
	if errors.Is(err, ErrRepoNotFound) {
		s.fail(w, r, errNotFound("no such installation"))
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := strings.ToLower(deref(params.Q))
	var matched []GitHubRepo
	for _, gr := range repos {
		if q == "" || strings.Contains(strings.ToLower(gr.Name), q) {
			matched = append(matched, gr)
		}
	}
	slices.SortFunc(matched, func(a, b GitHubRepo) int { return strings.Compare(a.Name, b.Name) })
	start, _ := strconv.Atoi(deref(params.Cursor))
	limit := page(nil, params.Limit).Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	start = min(max(start, 0), len(matched))
	items := []apiv1.GithubRepository{}
	var next *string
	if login != "" {
		for i := start; i < len(matched); i++ {
			if len(items) == limit {
				next = new(strconv.Itoa(i))
				break
			}
			gr := matched[i]
			ok, err := s.canReadRepo(ctx, login, installation, gr)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			if ok {
				items = append(items, apiv1.GithubRepository{Id: gr.ID, Owner: gr.Owner, Name: gr.Name,
					DefaultBranch: gr.DefaultBranch, Private: gr.Private})
			}
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Items      []apiv1.GithubRepository `json:"items"`
		NextCursor *string                  `json:"nextCursor,omitempty"`
	}{items, next})
}

// ListProjects implements GET /teams/{team}/projects.
func (s *Server) ListProjects(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId, params apiv1.ListProjectsParams) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	ps, next, err := s.store.Projects.ListByTeam(ctx, team.ID, page(params.Cursor, params.Limit))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []apiv1.Project{}
	for _, p := range ps {
		if !c.Allowed(viewPerm, team.ID, p.ID) {
			continue // a membership limited to other projects
		}
		po, err := s.projectOut(ctx, p)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out = append(out, po)
	}
	writeJSON(w, http.StatusOK, apiv1.ProjectList{Items: out, NextCursor: optString(next)})
}

// CreateProject implements POST /teams/{team}/projects. The caller must be
// able to read the repository on GitHub (checked through the App). The
// project's production environment is created with it, at
// <slug>.<mainDomain>.
func (s *Server) CreateProject(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	var in apiv1.CreateProjectJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || in.Repo.Owner == "" || in.Repo.Name == "" || in.Repo.InstallationId == 0 {
		s.fail(w, r, errBadRequest("name and repo (owner, name, installationId) are required"))
		return
	}
	slug := deref(in.Slug)
	if slug == "" {
		slug = slugify(in.Name)
	}
	if err := checkSlug(slug); err != nil {
		s.fail(w, r, err)
		return
	}
	root := deref(in.RootDirectory)
	if root == "" {
		root = "."
	}
	if err := checkRoot(root); err != nil {
		s.fail(w, r, err)
		return
	}
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if info.MainDomain == "" {
		s.fail(w, r, errBadRequest("the install has no main domain (PloydConfig spec.mainDomain)"))
		return
	}
	gr, err := s.checkRepoAccess(ctx, c, in.Repo)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	branch := deref(in.ProductionBranch)
	if branch == "" {
		branch = gr.DefaultBranch
	}
	if branch == "" {
		branch = "main"
	}
	p := db.NewProject(team.ID, slug, in.Name, gr.Owner, gr.Name, in.Repo.InstallationId, branch)
	p.RootDirectory = root
	hostname := slug + "." + info.MainDomain
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if p, err = rp.Projects.Create(ctx, p); err != nil {
			if errors.Is(err, db.ErrConflict) {
				return errConflict("conflict", "a project with slug "+slug+" already exists")
			}
			return err
		}
		env, err := rp.Environments.Create(ctx, db.Environment{ProjectID: p.ID, Kind: "production",
			RefBranch: &branch, Hostname: hostname})
		if err != nil {
			if errors.Is(err, db.ErrConflict) {
				return errConflict("hostname_taken", hostname+" is already in use")
			}
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "project", p.ID); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "environment", env.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, team.ID, "project.create", "project", p.ID,
			map[string]any{"slug": slug, "repo": gr.Owner + "/" + gr.Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeProject(w, r, http.StatusCreated, p)
}

// GetProject implements GET /projects/{project}.
func (s *Server) GetProject(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	s.writeProject(w, r, http.StatusOK, *targetFrom(r).Project)
}

// UpdateProject implements PATCH /projects/{project}.
func (s *Server) UpdateProject(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := *targetFrom(r).Project
	var in apiv1.UpdateProjectJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.Name != nil {
		if strings.TrimSpace(*in.Name) == "" {
			s.fail(w, r, errBadRequest("name cannot be empty"))
			return
		}
		p.Name = strings.TrimSpace(*in.Name)
	}
	if in.ProductionBranch != nil {
		if *in.ProductionBranch == "" {
			s.fail(w, r, errBadRequest("productionBranch cannot be empty"))
			return
		}
		if p.PreviewMode == "branch" && p.PreviewBranch != nil && *p.PreviewBranch == *in.ProductionBranch {
			s.fail(w, r, errBadRequest("the production branch cannot be the preview branch"))
			return
		}
		p.ProductionBranch = *in.ProductionBranch
	}
	if in.RootDirectory != nil {
		root := *in.RootDirectory
		if root == "" {
			root = "."
		}
		if err := checkRoot(root); err != nil {
			s.fail(w, r, err)
			return
		}
		p.RootDirectory = root
	}
	if in.Preview != nil {
		p.PreviewMode, p.PreviewBranch = string(in.Preview.Mode), in.Preview.Branch
		switch {
		case p.PreviewMode == "branch" && (p.PreviewBranch == nil || *p.PreviewBranch == ""):
			s.fail(w, r, errBadRequest("preview mode branch needs preview.branch"))
			return
		case p.PreviewMode == "branch" && *p.PreviewBranch == p.ProductionBranch:
			s.fail(w, r, errBadRequest("the preview branch cannot be the production branch"))
			return
		case p.PreviewMode != "branch":
			p.PreviewBranch = nil
		}
	}
	if in.RuntimePublicEnv != nil {
		p.RuntimePublicEnv = *in.RuntimePublicEnv
	}
	if in.Protection != nil {
		if in.Protection.Previews != nil {
			p.ProtectPreviews = *in.Protection.Previews
		}
		if in.Protection.Production != nil {
			p.ProtectProduction = *in.Protection.Production
		}
	}
	if in.RuntimeMemoryMiB != nil {
		if *in.RuntimeMemoryMiB < minRuntimeMiB || *in.RuntimeMemoryMiB > maxMemoryMiB {
			s.fail(w, r, errBadMemory("runtimeMemoryMiB", minRuntimeMiB))
			return
		}
		p.RuntimeMemoryMiB = *in.RuntimeMemoryMiB
	}
	if in.BuildMemoryMiB != nil {
		if *in.BuildMemoryMiB < minBuildMiB || *in.BuildMemoryMiB > maxMemoryMiB {
			s.fail(w, r, errBadMemory("buildMemoryMiB", minBuildMiB))
			return
		}
		p.BuildMemoryMiB = *in.BuildMemoryMiB
	}
	dbChanged := false
	if in.Database != nil {
		var d *string
		if *in.Database == apiv1.ProjectUpdateDatabaseSqlite {
			d = new("sqlite")
		}
		dbChanged = dbChanged || (d == nil) != (p.Database == nil)
		p.Database = d
	}
	if in.DatabaseSeedPreviews != nil {
		dbChanged = dbChanged || *in.DatabaseSeedPreviews != p.DatabaseSeedPreviews
		p.DatabaseSeedPreviews = *in.DatabaseSeedPreviews
	}
	if in.GithubWriteAccess != nil {
		p.GithubWriteAccess = *in.GithubWriteAccess
	}
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if p, err = rp.Projects.Update(ctx, p); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "project", p.ID); err != nil {
			return err
		}
		if in.Preview != nil {
			// Previews the new mode does not ask for go now (WP-12).
			if err := s.deletePreviewsNotWanted(ctx, rp, c, p); err != nil {
				return err
			}
		}
		if in.Protection != nil || dbChanged {
			// The edge reads each preview's protection from its project;
			// projecting the previews again refreshes their CRs too.
			envs, err := rp.Environments.ListByProject(ctx, p.ID)
			if err != nil {
				return err
			}
			for _, e := range envs {
				if e.Kind == "preview" && e.State != "deleted" {
					if _, err := rp.Outbox.Enqueue(ctx, "environment", e.ID); err != nil {
						return err
					}
				}
			}
		}
		if in.ProductionBranch != nil || in.Protection != nil || dbChanged {
			// The production environment follows the branch and carries
			// the protection.
			env, err := rp.Environments.GetProduction(ctx, p.ID)
			if err == nil {
				if _, err := rp.Outbox.Enqueue(ctx, "environment", env.ID); err != nil {
					return err
				}
			} else if !errors.Is(err, db.ErrNotFound) {
				return err
			}
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "project.update", "project", p.ID, nil)
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeProject(w, r, http.StatusOK, p)
}

// DeleteProject implements DELETE /projects/{project}. The outbox entry
// names a project that no longer exists, which tells the reconciler to
// delete its CRs.
func (s *Server) DeleteProject(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := *targetFrom(r).Project
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		envs, err := rp.Environments.ListByProject(ctx, p.ID)
		if err != nil {
			return err
		}
		if err := rp.Projects.Delete(ctx, p.ID); err != nil {
			return err
		}
		for _, e := range envs {
			if _, err := rp.Outbox.Enqueue(ctx, "environment", e.ID); err != nil {
				return err
			}
		}
		if _, err := rp.Outbox.Enqueue(ctx, "project", p.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "project.delete", "project", p.ID, map[string]any{"slug": p.Slug})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// SetAutoDeploy implements PUT /projects/{project}/auto-deploy: pause or
// resume (after a rollback, UC1) deploying production on push.
func (s *Server) SetAutoDeploy(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := *targetFrom(r).Project
	var in apiv1.SetAutoDeployJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Projects.SetAutoDeployPaused(ctx, p.ID, in.Paused); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "project", p.ID); err != nil {
			return err
		}
		action := "project.auto_deploy.resume"
		if in.Paused {
			action = "project.auto_deploy.pause"
		}
		return s.auditTx(ctx, rp, c, p.TeamID, action, "project", p.ID, nil)
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p.AutoDeployPaused = in.Paused
	s.writeProject(w, r, http.StatusOK, p)
}
