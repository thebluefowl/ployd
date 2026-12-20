// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"regexp"

	openapi_types "github.com/oapi-codegen/runtime/types"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/teamquota"
)

type openapiEmail = openapi_types.Email

const viewPerm = authz.View

// hostnameRE is an RFC 1123 DNS name in lower case (as the PloydConfig CRD
// validates it).
var hostnameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$`)

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func permNames(ps []string) []apiv1.PermissionName {
	out := make([]apiv1.PermissionName, len(ps))
	for i, p := range ps {
		out[i] = apiv1.PermissionName(p)
	}
	return out
}

func userToAPI(u db.User) apiv1.User {
	out := apiv1.User{Id: u.ID, Name: u.Name, GithubLogin: u.GithubLogin, AvatarUrl: u.AvatarURL}
	if u.Email != nil {
		out.Email = new(openapiEmail(*u.Email))
	}
	return out
}

func teamToAPI(t db.Team) apiv1.Team {
	out := apiv1.Team{Id: t.ID, Slug: t.Slug, Name: t.Name, Namespace: new(t.Namespace), CreatedAt: new(t.CreatedAt.UTC())}
	if len(t.Quota) > 0 {
		out.Quota = new(quotaToAPI(teamquota.FromMap(t.Quota))) // the team's overrides (WP-18 d)
	}
	return out
}

func roleToAPI(r db.Role, members int) apiv1.Role {
	return apiv1.Role{Id: r.ID, TeamId: r.TeamID, Name: r.Name, Template: new(apiv1.RoleTemplate(r.Template)),
		Permissions: permNames(r.Permissions), MemberCount: new(members), CreatedAt: new(r.CreatedAt.UTC()),
		UpdatedAt: new(r.UpdatedAt.UTC())}
}

func urlOf(hostname string) string { return "https://" + hostname }

func projectToAPI(p db.Project, prodHostname string) apiv1.Project {
	out := apiv1.Project{
		Id: p.ID, TeamId: p.TeamID, Slug: p.Slug, Name: p.Name,
		Repo:             apiv1.Repo{Owner: p.RepoOwner, Name: p.RepoName, InstallationId: p.RepoInstallationID},
		ProductionBranch: p.ProductionBranch, RootDirectory: p.RootDirectory,
		AutoDeployPaused: p.AutoDeployPaused, RuntimePublicEnv: p.RuntimePublicEnv,
		RuntimeMemoryMiB: new(p.RuntimeMemoryMiB), BuildMemoryMiB: new(p.BuildMemoryMiB),
		NodeVersion: p.NodeVersion, ProductionUrl: urlOf(prodHostname), DefinedInRepo: new([]string{}),
		CreatedAt: p.CreatedAt.UTC(),
	}
	if p.Framework != nil {
		out.Framework = new(apiv1.Framework(*p.Framework))
	}
	if p.Workload != nil {
		out.Workload = new(apiv1.WorkloadType(*p.Workload))
	}
	out.Database, out.DatabaseSeedPreviews = new(apiv1.ProjectDatabaseNone), new(p.DatabaseSeedPreviews)
	out.GithubWriteAccess = new(p.GithubWriteAccess)
	if p.Database != nil {
		out.Database = new(apiv1.ProjectDatabase(*p.Database))
	}
	out.Preview.Mode, out.Preview.Branch = apiv1.PreviewMode(p.PreviewMode), p.PreviewBranch
	out.Protection.Previews, out.Protection.Production = p.ProtectPreviews, p.ProtectProduction
	return out
}

func envToAPI(e db.Environment) apiv1.Environment {
	state := e.State
	if e.QueuedAt != nil && e.Asleep && state != "deleted" {
		// The operator mirrors a sleeping Deployment as "sleeping"; a wake
		// the cap refused is still waiting.
		state = "queued"
	}
	out := apiv1.Environment{Id: e.ID, ProjectId: e.ProjectID, Kind: apiv1.EnvironmentKind(e.Kind),
		Hostname: e.Hostname, Url: urlOf(e.Hostname), State: apiv1.EnvironmentState(state),
		CurrentReleaseId: e.CurrentReleaseID, LastRequestAt: e.LastRequestAt, CountsTowardCap: new(false),
		CreatedAt: new(e.CreatedAt.UTC())}
	out.Ref.Branch, out.Ref.PullRequest = e.RefBranch, e.RefPR
	if e.DBSizeBytes != nil {
		out.Database = &struct {
			SizeBytes *int64  `json:"sizeBytes,omitempty"`
			Warning   *string `json:"warning,omitempty"`
		}{SizeBytes: e.DBSizeBytes}
		if *e.DBSizeBytes > DatabaseWarnBytes {
			out.Database.Warning = new("the database is over 250 MB: restores and cold starts slow down as it grows")
		}
	}
	return out
}

func buildToAPI(b db.Build) apiv1.Build {
	return apiv1.Build{Id: b.ID, ProjectId: b.ProjectID, CommitSha: b.CommitSHA, CommitMessage: b.CommitMessage,
		Branch: b.Branch, PullRequest: b.PRNumber, FromFork: new(b.FromFork), Status: apiv1.BuildStatus(b.Status),
		Trigger: apiv1.BuildTrigger(b.Trigger), TriggeredBy: b.TriggeredBy, BuildKey: b.BuildKey,
		ReusedReleaseId: b.ReusedReleaseID, FailureReason: b.FailureReason, CreatedAt: b.CreatedAt.UTC(),
		StartedAt: b.StartedAt, FinishedAt: b.FinishedAt, QueueReason: b.QueueReason}
}

func releaseToAPI(r db.Release, env db.Environment, commitSHA string) apiv1.Release {
	out := apiv1.Release{Id: r.ID, EnvironmentId: r.EnvironmentID, BuildId: r.BuildID, Source: apiv1.ReleaseSource(r.Source),
		RolledBackFrom: r.RolledBackFrom, Workload: apiv1.WorkloadType(r.Workload), EnvSnapshotHash: r.EnvSnapshotHash,
		Pinned: r.Pinned, Current: new(env.CurrentReleaseID != nil && *env.CurrentReleaseID == r.ID),
		CreatedAt: r.CreatedAt.UTC(), CreatedBy: r.CreatedBy, Url: new(urlOf(env.Hostname)),
		CommitSha: optString(commitSHA)}
	if r.ResolvedConfig != nil {
		out.ResolvedConfig = new(r.ResolvedConfig)
	}
	return out
}

func envVarToAPI(v db.EnvVar, p db.Project) apiv1.EnvVar {
	out := apiv1.EnvVar{Id: v.ID, Key: v.Key, Kind: apiv1.EnvKind(v.Kind), Scope: v.Scope, UpdatedAt: v.UpdatedAt.UTC(),
		UpdatedBy: v.UpdatedBy, ReachesBrowser: new(v.Kind == "runtime_public" && p.RuntimePublicEnv)}
	if v.Source == db.SourceExternal && v.ExtStore != nil && v.ExtKey != nil {
		out.External = &apiv1.ExternalSecretRef{Store: *v.ExtStore, Key: *v.ExtKey, Property: v.ExtProperty}
	}
	return out
}
