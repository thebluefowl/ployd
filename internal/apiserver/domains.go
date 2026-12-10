// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/domains"
)

// Custom domains (WP-17). The rules are internal/domains; the operator
// does the certificate and the listener (internal/operator/domain.go).

// DomainChecker is the DNS checker ployd-api runs every minute
// (cmd/ployd-api); verifyDomain runs it for one domain.
func (s *Server) DomainChecker() *domains.Checker { return s.domains }

func newDomainChecker(cfg Config) *domains.Checker {
	r := cfg.DomainResolver
	if r == nil {
		r = domains.NewResolver("")
	}
	return &domains.Checker{Store: cfg.Store, Resolver: r, Log: cfg.Logger, Now: cfg.Now,
		Target: func(ctx context.Context) (domains.Target, error) {
			info, err := cfg.Install.Get(ctx)
			if err != nil {
				return domains.Target{}, err
			}
			return cfg.DomainTarget.For(info.MainDomain), nil
		}}
}

func (s *Server) domainToAPI(ctx context.Context, d db.Domain) (apiv1.Domain, error) {
	target, err := s.domains.Target(ctx)
	if err != nil {
		return apiv1.Domain{}, err
	}
	out := apiv1.Domain{Id: d.ID, ProjectId: d.ProjectID, EnvironmentId: d.EnvironmentID, Hostname: d.Hostname,
		State: apiv1.DomainState(domains.State(d.VerificationState, d.TLSState)), Message: d.Message,
		LastCheckedAt: d.LastCheckedAt}
	out.Dns.Target = target.CNAME
	out.Dns.OwnershipRecord = domains.ChallengeName(d.Hostname)
	out.Dns.OwnershipValue = d.OwnershipValue
	if len(target.Addresses) > 0 {
		out.Dns.Addresses = &target.Addresses
		if out.Dns.Target == "" {
			out.Dns.Target = target.Addresses[0]
		}
	}
	return out, nil
}

func (s *Server) writeDomain(w http.ResponseWriter, r *http.Request, status int, d db.Domain) {
	out, err := s.domainToAPI(r.Context(), d)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, status, out)
}

// ListDomains implements GET /projects/{project}/domains.
func (s *Server) ListDomains(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	list, err := s.store.Domains.ListByProject(ctx, targetFrom(r).Project.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiv1.Domain, 0, len(list))
	for _, d := range list {
		v, err := s.domainToAPI(ctx, d)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// CreateDomain implements POST /projects/{project}/domains: one project per
// hostname in the install, never a name of the install's own domains.
func (s *Server) CreateDomain(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := targetFrom(r).Project
	var in apiv1.CreateDomainJSONBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	host := domains.Normalize(in.Hostname)
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := domains.Validate(host, info.MainDomain, info.PreviewDomain); err != nil {
		if errors.Is(err, domains.ErrReserved) {
			s.fail(w, r, errConflict("hostname_reserved", err.Error()))
		} else {
			s.fail(w, r, errBadRequest(err.Error()))
		}
		return
	}
	var env db.Environment
	if in.EnvironmentId != nil && *in.EnvironmentId != "" {
		env, err = s.store.Environments.Get(ctx, *in.EnvironmentId)
		if errors.Is(err, db.ErrNotFound) || (err == nil && env.ProjectID != p.ID) {
			s.fail(w, r, errBadRequest("environmentId is not an environment of this project"))
			return
		}
	} else {
		env, err = s.store.Environments.GetProduction(ctx, p.ID)
		if errors.Is(err, db.ErrNotFound) {
			s.fail(w, r, errConflict("conflict", "the project has no production environment yet"))
			return
		}
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	taken := errConflict("hostname_taken", host+" is already used by a project on this install")
	var saved db.Domain
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		if _, err := rp.Environments.GetByHostname(ctx, host); err == nil {
			return taken
		} else if !errors.Is(err, db.ErrNotFound) {
			return err
		}
		if n, err := rp.Domains.CountByEnvironment(ctx, env.ID); err != nil {
			return err
		} else if n >= domains.MaxPerEnvironment {
			return errConflict("conflict", fmt.Sprintf("an environment has at most %d custom domains", domains.MaxPerEnvironment))
		}
		tok, err := rp.Domains.ProjectToken(ctx, p.ID, domains.NewToken())
		if err != nil {
			return err
		}
		saved, err = rp.Domains.Create(ctx, db.Domain{ProjectID: p.ID, EnvironmentID: env.ID, Hostname: host,
			OwnershipValue: tok})
		if errors.Is(err, db.ErrConflict) {
			return taken
		}
		if err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, domains.OutboxKind, saved.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "domain.create", "domain", saved.ID,
			map[string]any{"hostname": host, "environmentId": env.ID})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeDomain(w, r, http.StatusCreated, saved)
}

// GetDomain implements GET /domains/{domain}.
func (s *Server) GetDomain(w http.ResponseWriter, r *http.Request, _ string) {
	s.writeDomain(w, r, http.StatusOK, *targetFrom(r).Domain)
}

// DeleteDomain implements DELETE /domains/{domain}: the hostname leaves the
// route, its listener and certificate go (the operator deletes the CR).
func (s *Server) DeleteDomain(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	d := t.Domain
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Domains.Delete(ctx, d.ID); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, domains.OutboxKind, d.ID); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "environment", d.EnvironmentID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Team.ID, "domain.delete", "domain", d.ID,
			map[string]any{"hostname": d.Hostname})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// VerifyDomain implements POST /domains/{domain}/verify: the DNS check now.
func (s *Server) VerifyDomain(w http.ResponseWriter, r *http.Request, _ string) {
	d, err := s.domains.CheckDomain(r.Context(), targetFrom(r).Domain.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeDomain(w, r, http.StatusOK, d)
}
