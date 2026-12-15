// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bindSystemRoleByName(t *testing.T, s store.Store, userID, roleName string) {
	t.Helper()
	ctx := context.Background()
	rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func bindProjectRoleByName(t *testing.T, s store.Store, userID, roleName, projectID string) {
	t.Helper()
	ctx := context.Background()
	rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func assertNoCatalogPerms(t *testing.T, perms []string, msg string) {
	t.Helper()
	for _, p := range perms {
		assert.False(t,
			strings.HasPrefix(p, "skill.") || strings.HasPrefix(p, "template.") || strings.HasPrefix(p, "harness_config."),
			"%s: unexpected catalog permission %q", msg, p)
	}
}

func assertAllProjectApplicable(t *testing.T, perms []string, msg string) {
	t.Helper()
	for _, p := range perms {
		applies, reviewed := permissions.AppliesToExistingProjectTarget(p)
		assert.True(t, reviewed && applies,
			"%s: permission %q does not apply to existing project targets (reviewed=%v applies=%v)", msg, p, reviewed, applies)
	}
}

func TestGetEffectivePermissions_ProjectScope_CatalogAndApplicability(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projP := tid("catscope-proj-p")
	projQ := tid("catscope-proj-q")
	for _, pid := range []string{projP, projQ} {
		require.NoError(t, s.CreateProject(ctx, &store.Project{
			ID: pid, Name: pid, Slug: pid, Created: time.Now(), Updated: time.Now(),
		}))
	}

	// 1. hub-member without project binding on P
	memberID := tid("catscope-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "catscope-member@test.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, memberID, store.SystemRoleHubMember)

	memberSysPerms, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, memberID, store.RoleScopeSystem, "")
	require.NoError(t, err)
	assert.Contains(t, memberSysPerms, "skill.read")
	assert.Contains(t, memberSysPerms, "template.read")
	assert.Contains(t, memberSysPerms, "harness_config.read")
	assert.Contains(t, memberSysPerms, "user.read")

	memberProjPerms, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, memberID, store.RoleScopeProject, projP)
	require.NoError(t, err)
	assertNoCatalogPerms(t, memberProjPerms, "hub-member at project scope")
	assertAllProjectApplicable(t, memberProjPerms, "hub-member at project scope")

	// 2. hub-viewer without project binding on P
	viewerID := tid("catscope-viewer")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: viewerID, Email: "catscope-viewer@test.com", DisplayName: "Viewer",
		Role: store.UserRoleViewer, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, viewerID, store.SystemRoleHubViewer)

	viewerProjPerms, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, viewerID, store.RoleScopeProject, projP)
	require.NoError(t, err)
	assertNoCatalogPerms(t, viewerProjPerms, "hub-viewer at project scope")
	assertAllProjectApplicable(t, viewerProjPerms, "hub-viewer at project scope")

	// 3. Custom system-scope role with catalog + non-catalog + hub-only permissions
	customUserID := tid("catscope-custom")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: customUserID, Email: "catscope-custom@test.com", DisplayName: "Custom",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	customRD, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "custom-sys-auditor",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"skill.read", "template.read", "harness_config.read", "agent.read", "user.read"},
		System:      false,
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: customRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      customUserID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	customProjPerms, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, customUserID, store.RoleScopeProject, projP)
	require.NoError(t, err)
	assert.Contains(t, customProjPerms, "agent.read", "non-catalog project-applicable system permission must be retained")
	assertNoCatalogPerms(t, customProjPerms, "custom system role at project scope")
	assertAllProjectApplicable(t, customProjPerms, "custom system role at project scope")

	customSysPerms, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, customUserID, store.RoleScopeSystem, "")
	require.NoError(t, err)
	assert.Contains(t, customSysPerms, "skill.read")
	assert.Contains(t, customSysPerms, "user.read")

	// 4. hub-admin and super-admin retain catalogCrossScopeRoles project-applicable perms, omit hub-only perms
	hubAdminID := tid("catscope-hubadmin")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: hubAdminID, Email: "catscope-hubadmin@test.com", DisplayName: "HubAdmin",
		Role: store.UserRoleAdmin, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, hubAdminID, store.SystemRoleHubAdmin)

	hubAdminProjPerms, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, hubAdminID, store.RoleScopeProject, projP)
	require.NoError(t, err)
	assert.Contains(t, hubAdminProjPerms, "skill.read", "hub-admin in catalogCrossScopeRoles retains plain skill.read")
	assert.NotContains(t, hubAdminProjPerms, "skill.create_global")
	assert.NotContains(t, hubAdminProjPerms, "template.create_global")
	assert.NotContains(t, hubAdminProjPerms, "user.read")
	assertAllProjectApplicable(t, hubAdminProjPerms, "hub-admin at project scope")

	superAdminID := tid("catscope-superadmin")
	createTestUserWithRole(t, s, superAdminID, "catscope-superadmin@test.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)

	superAdminProjPerms, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, superAdminID, store.RoleScopeProject, projP)
	require.NoError(t, err)
	assert.Contains(t, superAdminProjPerms, "skill.read")
	assert.Contains(t, superAdminProjPerms, "template.read")
	assert.Contains(t, superAdminProjPerms, "harness_config.read")
	assert.NotContains(t, superAdminProjPerms, "skill.create_global")
	assert.NotContains(t, superAdminProjPerms, "template.create_global")
	assert.NotContains(t, superAdminProjPerms, "user.read")
	assertAllProjectApplicable(t, superAdminProjPerms, "super-admin at project scope")

	// 5. Project-scoped binding on P grants catalog permissions for P, not Q
	projMemberID := tid("catscope-projmember")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: projMemberID, Email: "catscope-projmember@test.com", DisplayName: "ProjMember",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, projMemberID, store.SystemRoleHubMember)
	bindProjectRoleByName(t, s, projMemberID, store.ProjectRoleMember, projP)

	pmPermsP, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, projMemberID, store.RoleScopeProject, projP)
	require.NoError(t, err)
	assert.Contains(t, pmPermsP, "skill.read")
	assert.Contains(t, pmPermsP, "template.read")
	assert.Contains(t, pmPermsP, "harness_config.read")

	pmPermsQ, err := srv.authzService.GetEffectivePermissions(ctx, store.RoleBindingPrincipalUser, projMemberID, store.RoleScopeProject, projQ)
	require.NoError(t, err)
	assertNoCatalogPerms(t, pmPermsQ, "project-member on P evaluated at project Q")
}

func TestCanDelegate_ProjectScope_DeniesNonAdminSystemCatalogGrants(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projP := tid("candel-proj-p")
	projQ := tid("candel-proj-q")
	for _, pid := range []string{projP, projQ} {
		require.NoError(t, s.CreateProject(ctx, &store.Project{
			ID: pid, Name: pid, Slug: pid, Created: time.Now(), Updated: time.Now(),
		}))
	}

	memberID := tid("candel-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "candel-member@test.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, memberID, store.SystemRoleHubMember)
	bindProjectRoleByName(t, s, memberID, store.ProjectRoleOwner, projP)

	actor := NewAuthenticatedUser(memberID, "candel-member@test.com", "Member", store.UserRoleMember, "session")

	// On project Q (no project binding): hub-member catalog perms cannot be delegated.
	for _, perm := range []string{"skill.read", "template.read", "harness_config.read"} {
		dec := srv.authzService.CanDelegate(ctx, actor, GrantDescriptor{
			Type:                  GrantTypeCustomRole,
			ScopeType:             store.RoleScopeProject,
			ScopeID:               projQ,
			CustomRolePermissions: []string{perm},
		})
		assert.False(t, dec.Allowed, "hub-member must not delegate %s at project Q", perm)
	}

	// On project P (has project-owner binding): delegation is allowed.
	for _, perm := range []string{"skill.read", "template.read", "harness_config.read"} {
		dec := srv.authzService.CanDelegate(ctx, actor, GrantDescriptor{
			Type:                  GrantTypeCustomRole,
			ScopeType:             store.RoleScopeProject,
			ScopeID:               projP,
			CustomRolePermissions: []string{perm},
		})
		assert.True(t, dec.Allowed, "project-owner on P should delegate %s at project P (reason: %s)", perm, dec.Reason)
	}

	// Creating a project-scope custom role definition (scopeID == "") as hub-member
	// must also deny delegating catalog permissions.
	dec := srv.authzService.CanDelegate(ctx, actor, GrantDescriptor{
		Type:                  GrantTypeCustomRole,
		ScopeType:             store.RoleScopeProject,
		ScopeID:               "",
		CustomRolePermissions: []string{"template.read"},
	})
	assert.False(t, dec.Allowed, "non-admin hub-member must not delegate template.read for a project-scope custom role")
}

func TestEvaluateUserDelegatorAuthority_ProjectScope_DeniesNonAdminSystemCatalogGrants(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projP := tid("delauth-proj-p")
	projQ := tid("delauth-proj-q")
	for _, pid := range []string{projP, projQ} {
		require.NoError(t, s.CreateProject(ctx, &store.Project{
			ID: pid, Name: pid, Slug: pid, Created: time.Now(), Updated: time.Now(),
		}))
	}

	userID := tid("delauth-user")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "delauth-user@test.com", DisplayName: "DelAuth",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, userID, store.SystemRoleHubMember)
	bindProjectRoleByName(t, s, userID, store.ProjectRoleMember, projP)

	for _, tc := range []struct {
		resType string
		permID  string
	}{
		{permissions.ResourceSkill, "skill.read"},
		{permissions.ResourceTemplate, "template.read"},
		{permissions.ResourceHarnessConfig, "harness_config.read"},
	} {
		resQ := Resource{Type: tc.resType, ID: "rec-q", ParentType: "project", ParentID: projQ}
		allowed, _, err := srv.authzService.EvaluateUserDelegatorAuthority(ctx, userID, resQ, ActionRead, tc.permID, store.RoleScopeProject, projQ)
		require.NoError(t, err)
		assert.False(t, allowed, "hub-member without project binding on Q must not authorize %s at project Q", tc.permID)

		resP := Resource{Type: tc.resType, ID: "rec-p", ParentType: "project", ParentID: projP}
		allowed, _, err = srv.authzService.EvaluateUserDelegatorAuthority(ctx, userID, resP, ActionRead, tc.permID, store.RoleScopeProject, projP)
		require.NoError(t, err)
		assert.True(t, allowed, "project-member on P must authorize %s at project P", tc.permID)

		resGlobal := Resource{Type: tc.resType, ID: "rec-g", ScopeKind: "global"}
		allowed, _, err = srv.authzService.EvaluateUserDelegatorAuthority(ctx, userID, resGlobal, ActionRead, tc.permID, store.RoleScopeSystem, "")
		require.NoError(t, err)
		assert.True(t, allowed, "hub-member must continue to authorize global %s at system scope", tc.permID)
	}
}

func TestResolveCatalogListScopes_TemplateCreate_StripsNonAdminSystemRole(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projP := tid("catlist-proj-p")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projP, Name: projP, Slug: projP, Created: time.Now(), Updated: time.Now(),
	}))

	userID := tid("catlist-user")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: userID, Email: "catlist-user@test.com", DisplayName: "CatList",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))

	// Seed a legacy/custom system-scope role carrying plain template.create directly in store.
	rd, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "legacy-sys-tpl-creator",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"template.create"},
		System:      false,
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	ident := NewAuthenticatedUser(userID, "catlist-user@test.com", "CatList", store.UserRoleMember, "session")

	scopeRes, err := srv.authzService.ResolveCatalogListScopes(ctx, ident, permissions.ResourceTemplate, "template.create")
	require.NoError(t, err)
	assert.False(t, scopeRes.Scopes.IsAll(), "non-admin system role must never produce ScopeSetAll for template.create")
	assert.True(t, scopeRes.Scopes.IsNone(), "non-admin system role without project binding must produce ScopeSetNone")

	userCtx := contextWithIdentity(ctx, ident)
	assert.False(t, srv.canCreateTemplateInScope(userCtx, store.TemplateScopeProject, "", ""))

	// Once bound as project-owner on P, explicit scope [P] is returned.
	bindProjectRoleByName(t, s, userID, store.ProjectRoleOwner, projP)
	scopeRes, err = srv.authzService.ResolveCatalogListScopes(ctx, ident, permissions.ResourceTemplate, "template.create")
	require.NoError(t, err)
	assert.False(t, scopeRes.Scopes.IsAll())
	assert.Equal(t, []string{projP}, scopeRes.Scopes.ProjectIDs())
	assert.True(t, srv.canCreateTemplateInScope(userCtx, store.TemplateScopeProject, "", ""))
}

func TestHandleExplainAndConstraintPreview_ProjectScope_OmitHubCatalogGrants(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projP := tid("explain-proj-p")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projP, Name: projP, Slug: projP, Created: time.Now(), Updated: time.Now(),
	}))

	memberID := tid("explain-member")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "explain-member@test.com", DisplayName: "ExplainMember",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, memberID, store.SystemRoleHubMember)

	// Access-constraint preview helper at project scope omits hub catalog grants.
	ap := srv.buildAffectedPrincipal(ctx, store.RoleBindingPrincipalUser, memberID, store.RoleScopeProject, projP, map[string]struct{}{"agent.read": {}})
	assertNoCatalogPerms(t, ap.CurrentPermissions, "buildAffectedPrincipal at project scope")
	assertAllProjectApplicable(t, ap.CurrentPermissions, "buildAffectedPrincipal at project scope")

	// handleExplain comparing against hub-member at project scope omits catalog grants from comparePerms.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/authz/explain", map[string]any{
		"mode":                 "effective_permissions",
		"action":               "read",
		"principalId":          memberID,
		"principalKind":        "user",
		"comparePrincipalId":   memberID,
		"comparePrincipalKind": "user",
		"resource": map[string]any{
			"type":      "project",
			"id":        projP,
			"projectId": projP,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp explainResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	var effIDs []string
	for _, ep := range resp.EffectivePermissions {
		effIDs = append(effIDs, ep.PermissionID)
	}
	assertNoCatalogPerms(t, effIDs, "handleExplain effectivePermissions at project scope")
	assertAllProjectApplicable(t, effIDs, "handleExplain effectivePermissions at project scope")
	if resp.CompareResult != nil {
		assertNoCatalogPerms(t, resp.CompareResult.Both, "handleExplain comparison both at project scope")
		assertNoCatalogPerms(t, resp.CompareResult.OnlyA, "handleExplain comparison onlyA at project scope")
		assertNoCatalogPerms(t, resp.CompareResult.OnlyB, "handleExplain comparison onlyB at project scope")
	}
}
