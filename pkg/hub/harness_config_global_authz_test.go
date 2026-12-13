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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHarnessConfigGlobalTwins_PermissionRegistered(t *testing.T) {
	manageScopes := permissions.UATManageScopesFor(permissions.ResourceHarnessConfig)
	for _, tc := range []struct {
		id     string
		action string
		scope  string
	}{
		{"harness_config.create_global", permissions.ActionCreateGlobal, "harness_config:create_global"},
		{"harness_config.update_global", permissions.ActionUpdateGlobal, "harness_config:update_global"},
		{"harness_config.delete_global", permissions.ActionDeleteGlobal, "harness_config:delete_global"},
	} {
		p, ok := permissions.Lookup(tc.id)
		require.True(t, ok, "permission %s must be registered", tc.id)
		assert.Equal(t, permissions.ResourceHarnessConfig, p.Resource)
		assert.Equal(t, tc.action, p.Action)
		assert.Equal(t, tc.scope, p.UATScope)
		assert.True(t, p.ExcludeFromManageAlias, "%s must be excluded from harness_config:manage", tc.id)
		assert.NotContains(t, manageScopes, tc.scope)

		applies, reviewed := permissions.AppliesToExistingProjectTarget(tc.id)
		assert.True(t, reviewed, "%s must be reviewed in AppliesToExistingProjectTarget", tc.id)
		assert.False(t, applies, "%s must not apply to existing project targets", tc.id)

		bounds, ok := permissions.PermissionAllowedBoundaries[tc.id]
		require.True(t, ok, "%s must be in PermissionAllowedBoundaries", tc.id)
		assert.Equal(t, []permissions.BoundaryKind{permissions.BoundaryKindHub}, bounds)
	}

	assert.Equal(t, ActionCreateGlobal, catalogWriteAction(permissions.ResourceHarnessConfig, store.HarnessConfigScopeGlobal, ActionCreate))
	assert.Equal(t, ActionUpdateGlobal, catalogWriteAction(permissions.ResourceHarnessConfig, store.HarnessConfigScopeGlobal, ActionUpdate))
	assert.Equal(t, ActionDeleteGlobal, catalogWriteAction(permissions.ResourceHarnessConfig, store.HarnessConfigScopeGlobal, ActionDelete))
	assert.Equal(t, ActionCreate, catalogWriteAction(permissions.ResourceHarnessConfig, store.HarnessConfigScopeProject, ActionCreate))
	assert.Equal(t, ActionUpdate, catalogWriteAction(permissions.ResourceHarnessConfig, store.HarnessConfigScopeProject, ActionUpdate))
	assert.Equal(t, ActionDelete, catalogWriteAction(permissions.ResourceHarnessConfig, store.HarnessConfigScopeProject, ActionDelete))
	assert.Equal(t, ActionCreate, catalogWriteAction(permissions.ResourceHarnessConfig, store.HarnessConfigScopeUser, ActionCreate))
}

func TestGlobalHarnessConfigWrite_RequiresTwinSelectorAndHubBoundary(t *testing.T) {
	srv, s := testServer(t)
	srv.SetStorage(newMockStorage("hc-global-twins"))
	ctx := context.Background()

	projID := tid("hc-global-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projID, Name: "hc-global-proj", Slug: "hc-global-proj", Created: time.Now(), Updated: time.Now(),
	}))

	// 1. global-catalog-author user
	authorID := tid("hc-gca-user")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: authorID, Email: "hc-gca@test.com", DisplayName: "Author",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, authorID, store.SystemRoleHubMember)
	bindSystemRoleByName(t, s, authorID, store.SystemRoleGlobalCatalogAuthor)
	authorIdent := NewAuthenticatedUser(authorID, "hc-gca@test.com", "Author", store.UserRoleMember, "session")

	// 2. Ordinary hub-member user
	memberID := tid("hc-member-user")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: memberID, Email: "hc-member@test.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, memberID, store.SystemRoleHubMember)
	memberIdent := NewAuthenticatedUser(memberID, "hc-member@test.com", "Member", store.UserRoleMember, "session")

	// 3. Super-admin for UAT tests
	adminID := tid("hc-admin-user")
	createTestUserWithRole(t, s, adminID, "hc-admin@test.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	ensureHubMembership(ctx, s, adminID)

	// global-catalog-author creates a global harness config.
	rec := doRequestAsUser(t, srv, authorIdent, http.MethodPost, "/api/v1/harness-configs", CreateHarnessConfigRequest{
		Name: "gca-global-hc", Harness: "claude", Scope: store.HarnessConfigScopeGlobal,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var createdResp CreateHarnessConfigResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&createdResp))
	hcID := createdResp.HarnessConfig.ID
	require.NotEmpty(t, hcID)

	// hub-member cannot create, update, patch, clone-to-global, or delete global harness configs.
	rec = doRequestAsUser(t, srv, memberIdent, http.MethodPost, "/api/v1/harness-configs", CreateHarnessConfigRequest{
		Name: "member-global-hc", Harness: "claude", Scope: store.HarnessConfigScopeGlobal,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestAsUser(t, srv, memberIdent, http.MethodPatch, "/api/v1/harness-configs/"+hcID, map[string]any{
		"description": "member edit",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestAsUser(t, srv, memberIdent, http.MethodPost, "/api/v1/harness-configs/"+hcID+"/clone", map[string]any{
		"name": "member-clone-global", "scope": store.HarnessConfigScopeGlobal,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doRequestAsUser(t, srv, memberIdent, http.MethodDelete, "/api/v1/harness-configs/"+hcID, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// global-catalog-author can PATCH, clone-to-global, and DELETE.
	rec = doRequestAsUser(t, srv, authorIdent, http.MethodPatch, "/api/v1/harness-configs/"+hcID, map[string]any{
		"description": "author edit",
	})
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	rec = doRequestAsUser(t, srv, authorIdent, http.MethodPost, "/api/v1/harness-configs/"+hcID+"/clone", map[string]any{
		"name": "gca-clone-global", "scope": store.HarnessConfigScopeGlobal,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var cloned store.HarnessConfig
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&cloned))

	rec = doRequestAsUser(t, srv, authorIdent, http.MethodDelete, "/api/v1/harness-configs/"+cloned.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

	// Super-admin UAT with ONLY plain harness_config:{read,create,update,delete} is denied (403) on global writes.
	plainTok := mintHubConfigToken(t, srv, adminID, hubBoundary(),
		"harness_config:read", "harness_config:create", "harness_config:update", "harness_config:delete")
	rec = callWithKey(t, srv, plainTok, http.MethodPost, "/api/v1/harness-configs", CreateHarnessConfigRequest{
		Name: "plain-uat-global", Harness: "claude", Scope: store.HarnessConfigScopeGlobal,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "plain create UAT must be denied on global create")

	rec = callWithKey(t, srv, plainTok, http.MethodPatch, "/api/v1/harness-configs/"+hcID, map[string]any{
		"description": "plain uat edit",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "plain update UAT must be denied on global update")

	rec = callWithKey(t, srv, plainTok, http.MethodPost, "/api/v1/harness-configs/"+hcID+"/clone", map[string]any{
		"name": "plain-uat-clone", "scope": store.HarnessConfigScopeGlobal,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "plain create UAT must be denied on clone to global")

	rec = callWithKey(t, srv, plainTok, http.MethodDelete, "/api/v1/harness-configs/"+hcID, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "plain delete UAT must be denied on global delete")

	// Super-admin UAT with *_global twins succeeds on global create, update, and delete.
	twinTok := mintHubConfigToken(t, srv, adminID, hubBoundary(),
		"harness_config:read", "harness_config:create_global", "harness_config:update_global", "harness_config:delete_global")
	rec = callWithKey(t, srv, twinTok, http.MethodPost, "/api/v1/harness-configs", CreateHarnessConfigRequest{
		Name: "twin-uat-global", Harness: "claude", Scope: store.HarnessConfigScopeGlobal,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var twinCreated CreateHarnessConfigResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&twinCreated))

	rec = callWithKey(t, srv, twinTok, http.MethodPatch, "/api/v1/harness-configs/"+twinCreated.HarnessConfig.ID, map[string]any{
		"description": "twin uat edit",
	})
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	rec = callWithKey(t, srv, twinTok, http.MethodDelete, "/api/v1/harness-configs/"+twinCreated.HarnessConfig.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

	// Project-scoped writes still use plain harness_config.{create,update,delete}.
	ownerID := tid("hc-proj-owner")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "hc-owner@test.com", DisplayName: "ProjOwner",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, ownerID, store.SystemRoleHubMember)
	bindProjectRoleByName(t, s, ownerID, store.ProjectRoleOwner, projID)
	ownerIdent := NewAuthenticatedUser(ownerID, "hc-owner@test.com", "ProjOwner", store.UserRoleMember, "session")

	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodPost, "/api/v1/harness-configs", CreateHarnessConfigRequest{
		Name: "proj-scoped-hc", Harness: "claude", Scope: store.HarnessConfigScopeProject, ScopeID: projID,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var projCreated CreateHarnessConfigResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&projCreated))

	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodPatch, "/api/v1/harness-configs/"+projCreated.HarnessConfig.ID, map[string]any{
		"description": "project owner edit",
	})
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodDelete, "/api/v1/harness-configs/"+projCreated.HarnessConfig.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
}

func TestHarnessConfigList_GlobalScopeCapabilities(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	projID := tid("hc-listcap-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID: projID, Name: "hc-listcap-proj", Slug: "hc-listcap-proj", Created: time.Now(), Updated: time.Now(),
	}))

	ownerID := tid("hc-listcap-owner")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "hc-listcap-owner@test.com", DisplayName: "Owner",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, ownerID, store.SystemRoleHubMember)
	bindProjectRoleByName(t, s, ownerID, store.ProjectRoleOwner, projID)
	ownerIdent := NewAuthenticatedUser(ownerID, "hc-listcap-owner@test.com", "Owner", store.UserRoleMember, "session")

	authorID := tid("hc-listcap-author")
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: authorID, Email: "hc-listcap-author@test.com", DisplayName: "Author",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}))
	bindSystemRoleByName(t, s, authorID, store.SystemRoleHubMember)
	bindSystemRoleByName(t, s, authorID, store.SystemRoleGlobalCatalogAuthor)
	authorIdent := NewAuthenticatedUser(authorID, "hc-listcap-author@test.com", "Author", store.UserRoleMember, "session")

	adminID := tid("hc-listcap-admin")
	createTestUserWithRole(t, s, adminID, "hc-listcap-admin@test.com", store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	ensureHubMembership(ctx, s, adminID)

	// Project owner without harness_config.create_global sees no create on ?scope=global.
	rec := doRequestAsUser(t, srv, ownerIdent, http.MethodGet, "/api/v1/harness-configs?scope=global", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var resp ListHarnessConfigsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.Capabilities)
	assert.Empty(t, resp.Capabilities.Actions, "project-owner without harness_config.create_global must not see create on ?scope=global")

	// global-catalog-author sees create on ?scope=global.
	rec = doRequestAsUser(t, srv, authorIdent, http.MethodGet, "/api/v1/harness-configs?scope=global", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	resp = ListHarnessConfigsResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.Capabilities)
	assert.Equal(t, []string{string(ActionCreate)}, resp.Capabilities.Actions)

	// Hub UAT with plain harness_config:create -> []; with harness_config:create_global -> ["create"].
	plainTok := mintHubConfigToken(t, srv, adminID, hubBoundary(), "harness_config:list", "harness_config:read", "harness_config:create")
	rec = callWithKey(t, srv, plainTok, http.MethodGet, "/api/v1/harness-configs?scope=global", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	resp = ListHarnessConfigsResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.Capabilities)
	assert.Empty(t, resp.Capabilities.Actions)

	twinTok := mintHubConfigToken(t, srv, adminID, hubBoundary(), "harness_config:list", "harness_config:read", "harness_config:create_global")
	rec = callWithKey(t, srv, twinTok, http.MethodGet, "/api/v1/harness-configs?scope=global", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	resp = ListHarnessConfigsResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.Capabilities)
	assert.Equal(t, []string{string(ActionCreate)}, resp.Capabilities.Actions)
}
