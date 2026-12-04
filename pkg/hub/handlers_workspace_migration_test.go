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

//go:build !no_sqlite && unix

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/workspacemigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type failMoveMover struct {
	workspacemigrate.OSMover
	moveErr error
}

func (m *failMoveMover) Move(ctx context.Context, paths workspacemigrate.Paths) (bool, error) {
	if m.moveErr != nil {
		return false, m.moveErr
	}
	return m.OSMover.Move(ctx, paths)
}

func configureSharedStorageForMigrationTest(t *testing.T, srv *Server) string {
	t.Helper()
	mountRoot := t.TempDir()
	shareRoot := filepath.Join(mountRoot, "primary")
	if err := os.MkdirAll(shareRoot, 0o755); err != nil {
		t.Fatalf("mkdir shareRoot: %v", err)
	}
	srv.config.ProjectStorageConfig = &config.V1ProjectStorageConfig{
		Backend: config.WorkspaceStorageBackendNFS,
		NFS: &config.V1NFSConfig{
			MountRoot: mountRoot,
			Shares: []config.V1NFSShare{{
				ID:     "primary",
				Server: "127.0.0.1",
				Export: "/export",
			}},
		},
	}
	srv.workspaceMigrateSync = true
	return shareRoot
}

func TestProjectWorkspaceMigration_FullFlowAndGuards(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	shareRoot := configureSharedStorageForMigrationTest(t, srv)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Hub Native Project",
		Slug: "hub-native-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Provision source workspace files on shared backend.
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "notes.md"), []byte("important workspace data"), 0o644); err != nil {
		t.Fatalf("write notes.md: %v", err)
	}

	// Add a stopped agent and a running agent on docker.
	agStopped := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "stopped-agent",
		Name:      "stopped-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseStopped),
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDir,
			Image:     "scion-agent:test",
		},
	}
	agRunning := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "running-agent",
		Name:      "running-agent",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		Runtime:   "docker",
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDir,
			Image:     "scion-agent:test",
		},
	}
	for _, a := range []*store.Agent{agStopped, agRunning} {
		if err := s.CreateAgent(ctx, a); err != nil {
			t.Fatalf("CreateAgent %s: %v", a.Slug, err)
		}
	}

	// 1. With experiment OFF, both routes return 404.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
		"dryRun":     true,
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST while experiment off: status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/workspace-migrations/latest", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET latest while experiment off: status = %d, want 404", rec.Code)
	}

	// Enable hub.workspace_migration experiment.
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	// 2. Reject invalid reincarnate scope with 400.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode":  "clone-per-agent",
		"gitRemote":   "https://github.com/org/repo",
		"reincarnate": "bogus",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reincarnate=bogus: status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// 3. Dry-run returns 200 with preflight checks and creates no migration row.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
		"dryRun":     true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dryRun: status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/workspace-migrations/latest", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET latest after dryRun: status = %d, want 404", rec.Code)
	}

	// 4. Running agent on an unverified runtime (docker) blocks with 409
	// running_unsupported_runtime under the default empty allowlist.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode":    "clone-per-agent",
		"gitRemote":     "https://github.com/org/repo",
		"defaultBranch": "main",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST with running unverified runtime: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	var blockResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &blockResp); err != nil || blockResp.Code != workspacemigrate.CheckRunningUnsupportedRuntime {
		t.Fatalf("expected %q block code, got %q (err=%v)", workspacemigrate.CheckRunningUnsupportedRuntime, blockResp.Code, err)
	}

	// Stop the running agent so the migration proceeds and rewrites both agents.
	if err := s.UpdateAgentStatus(ctx, agRunning.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}); err != nil {
		t.Fatalf("stop agRunning: %v", err)
	}

	// 5. Full migration flow on shared backend.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode":    "clone-per-agent",
		"gitRemote":     "https://github.com/org/repo",
		"defaultBranch": "main",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/workspace-migrations/latest", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET latest: status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var latestResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &latestResp); err != nil {
		t.Fatalf("decode latest: %v", err)
	}
	if latestResp.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("migration state = %q (err=%s: %s), want completed",
			latestResp.Migration.State, latestResp.Migration.ErrorCode, latestResp.Migration.ErrorDetail)
	}

	// Verify moved files, project fields (git_remote, labels, sharedDirs), and
	// rewritten agents (including clone URL and branch).
	destFile := filepath.Join(shareRoot, "projects", proj.ID, "shared-dirs", "orig-workspace", "notes.md")
	gotBytes, err := os.ReadFile(destFile)
	if err != nil || string(gotBytes) != "important workspace data" {
		t.Fatalf("orig-workspace/notes.md = (%q, %v)", string(gotBytes), err)
	}
	migratedProj, err := s.GetProject(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if migratedProj.SharingMode() != store.SharingModeClonePerAgent {
		t.Fatalf("SharingMode = %q, want clone-per-agent", migratedProj.SharingMode())
	}
	if migratedProj.GitRemote != "github.com/org/repo" {
		t.Fatalf("GitRemote = %q, want github.com/org/repo", migratedProj.GitRemote)
	}
	if migratedProj.Labels[store.LabelWorkspaceMode] != store.WorkspaceModePerAgent ||
		migratedProj.Labels[store.LabelCloneURL] != "https://github.com/org/repo.git" ||
		migratedProj.Labels[store.LabelSourceURL] != "github.com/org/repo" ||
		migratedProj.Labels[store.LabelDefaultBranch] != "main" {
		t.Fatalf("migrated labels = %v", migratedProj.Labels)
	}
	if len(migratedProj.SharedDirs) != 1 || migratedProj.SharedDirs[0].Name != "orig-workspace" || migratedProj.SharedDirs[0].ReadOnly {
		t.Fatalf("SharedDirs = %+v", migratedProj.SharedDirs)
	}
	for _, id := range []string{agStopped.ID, agRunning.ID} {
		ag, err := s.GetAgent(ctx, id)
		if err != nil {
			t.Fatalf("GetAgent %s: %v", id, err)
		}
		if ag.AppliedConfig.Workspace != "" || ag.AppliedConfig.Branch != "" || ag.AppliedConfig.GitClone == nil ||
			ag.AppliedConfig.GitClone.URL != "https://github.com/org/repo.git" || ag.AppliedConfig.GitClone.Branch != "main" {
			t.Fatalf("agent %s AppliedConfig not rewritten: %+v", ag.Slug, ag.AppliedConfig)
		}
	}

	// Stale-mode agent create straddling the commit (AppliedConfig resolved
	// for the pre-migration shared-plain workspace) must be rejected with
	// ErrVersionConflict and must not persist a shared-plain agent.
	staleAgentID := uuid.New().String()
	staleCreateErr := srv.commitAgentCreate(ctx, agentCreateWrite{
		Agent: &store.Agent{
			ID:        staleAgentID,
			Slug:      "stale-shared-ag",
			Name:      "stale-shared-ag",
			ProjectID: proj.ID,
			Phase:     string(state.PhaseCreated),
			AppliedConfig: &store.AgentAppliedConfig{
				Workspace: wsDir,
				Image:     "scion-agent:test",
			},
		},
		Slug:       "stale-shared-ag",
		Provenance: store.AuthorityProvenance{ProvenanceVersion: 1},
		Edge: &store.DelegationEdge{
			ID:            uuid.New().String(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   "dev-user",
			DelegateType:  store.DelegationPrincipalAgent,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       proj.ID,
			Role:          "agent-role-baseline",
		},
		Audit: &store.MutationAuditRecord{
			ID:                 uuid.New().String(),
			MutationType:       "agent.create",
			TargetType:         "agent",
			TargetID:           staleAgentID,
			ActorPrincipalKind: "user",
			ActorPrincipalID:   "dev-user",
		},
	})
	if !errors.Is(staleCreateErr, store.ErrVersionConflict) {
		t.Fatalf("stale-mode commitAgentCreate err = %v, want ErrVersionConflict", staleCreateErr)
	}
	if _, getErr := s.GetAgent(ctx, staleAgentID); !errors.Is(getErr, store.ErrNotFound) {
		t.Fatalf("stale agent should not have been persisted, getErr=%v", getErr)
	}

	// Authorization table with hub.workspace_migration enabled (pinned by
	// authzop catalog & bearer_disposition_matrix_test.go). Assert permitted
	// cases FIRST so denials are proven to come from authz, not preflight.
	ownerID := tid("wm-authz-owner")
	viewerID := tid("wm-authz-viewer")
	outsiderID := tid("wm-authz-outsider")
	otherProjID := tid("wm-authz-other-proj")
	createRS1Project(t, s, otherProjID, ownerID)
	createTestUserWithRole(t, s, viewerID, viewerID+"@test.com", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, s, outsiderID, outsiderID+"@test.com", store.UserRoleMember, store.SystemRoleHubMember)
	ensureHubMembership(ctx, s, ownerID)
	ensureHubMembership(ctx, s, viewerID)
	ensureHubMembership(ctx, s, outsiderID)
	ownerRD, err := s.GetRoleDefinitionByName(ctx, "project-owner", store.RoleScopeProject)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName project-owner: %v", err)
	}
	viewerRD, err := s.GetRoleDefinitionByName(ctx, "project-viewer", store.RoleScopeProject)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName project-viewer: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: ownerID, ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: ownerID,
	}); err != nil {
		t.Fatalf("bind owner: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: viewerID, ScopeType: store.RoleScopeProject, ScopeID: proj.ID, CreatedBy: ownerID,
	}); err != nil {
		t.Fatalf("bind viewer: %v", err)
	}

	mintUAT := func(uid string, b TokenBoundary, scopes ...string) string {
		key, _, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(uid), CreateTokenParams{
			UserID: uid, Name: "wm-uat-" + tid("k"), Boundary: b, Scopes: scopes,
		})
		if mErr != nil {
			t.Fatalf("CreateTokenWithParams(%s): %v", uid, mErr)
		}
		return key
	}
	ownerProjUpdateTok := mintUAT(ownerID, projectBoundary(proj.ID), "project:update")
	ownerHubUpdateTok := mintUAT(ownerID, hubBoundary(), "project:update")
	ownerProjReadOnlyTok := mintUAT(ownerID, projectBoundary(proj.ID), "project:read")
	ownerHubReadOnlyTok := mintUAT(ownerID, hubBoundary(), "project:read")
	ownerWrongProjTok := mintUAT(ownerID, projectBoundary(otherProjID), "project:update")
	viewerSessionTok, _, _, err := srv.userTokenService.GenerateTokenPair(viewerID, viewerID+"@test.com", "Viewer", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(viewer): %v", err)
	}
	outsiderSessionTok, _, _, err := srv.userTokenService.GenerateTokenPair(outsiderID, outsiderID+"@test.com", "Outsider", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(outsider): %v", err)
	}
	agentJWT, err := srv.GenerateAgentToken(agStopped.ID, proj.ID, nil, AgentRoleFull, nil)
	if err != nil {
		t.Fatalf("GenerateAgentToken: %v", err)
	}

	dryBody := map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
		"dryRun":     true,
	}
	authzCases := []struct {
		name       string
		token      string
		wantPost   int
		wantLatest int
	}{
		// Permitted cases first (proves route is live and reachable).
		{"owner project-boundary UAT with project:update", ownerProjUpdateTok, http.StatusOK, http.StatusOK},
		{"owner hub-boundary UAT with project:update", ownerHubUpdateTok, http.StatusOK, http.StatusOK},
		// Denied cases.
		{"owner project-boundary UAT without project:update", ownerProjReadOnlyTok, http.StatusForbidden, http.StatusForbidden},
		{"owner hub-boundary UAT without project:update", ownerHubReadOnlyTok, http.StatusForbidden, http.StatusForbidden},
		{"owner project-boundary UAT for wrong project", ownerWrongProjTok, http.StatusForbidden, http.StatusForbidden},
		{"project-viewer session lacking project.update", viewerSessionTok, http.StatusForbidden, http.StatusForbidden},
		{"non-member user session", outsiderSessionTok, http.StatusForbidden, http.StatusForbidden},
		{"agent JWT", agentJWT, http.StatusForbidden, http.StatusForbidden},
	}
	for _, tc := range authzCases {
		rPost := doRequestWithToken(t, srv, tc.token, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", dryBody)
		if rPost.Code != tc.wantPost {
			t.Fatalf("authz POST %s: status=%d, want %d (body=%s)", tc.name, rPost.Code, tc.wantPost, rPost.Body.String())
		}
		rGet := doRequestWithToken(t, srv, tc.token, http.MethodGet, "/api/v1/projects/"+proj.ID+"/workspace-migrations/latest", nil)
		if rGet.Code != tc.wantLatest {
			t.Fatalf("authz GET latest %s: status=%d, want %d (body=%s)", tc.name, rGet.Code, tc.wantLatest, rGet.Body.String())
		}
	}

	// 5. Writer guards and start double-check while claim is held on another project.
	proj2 := &store.Project{
		ID:   uuid.New().String(),
		Name: "Guarded Project",
		Slug: "guarded-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj2); err != nil {
		t.Fatalf("CreateProject proj2: %v", err)
	}
	claim := &store.ProjectWorkspaceMigration{
		ProjectID:     proj2.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateMoving,
		Step:          store.WorkspaceMigrationStateMoving,
	}
	if err := s.CreateProjectWorkspaceMigration(ctx, claim); err != nil {
		t.Fatalf("seed claim: %v", err)
	}

	// PATCH /projects/{id} -> 409 workspace_migration_in_progress.
	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+proj2.ID, map[string]any{"name": "Renamed"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("PATCH while claimed: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	// POST /projects/{id}/shared-dirs -> 409.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj2.ID+"/shared-dirs", map[string]any{"name": "extra"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST shared-dirs while claimed: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	// DELETE /projects/{id} -> 409.
	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+proj2.ID, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("DELETE project while claimed: status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	// Start double-check via beginStartDispatch -> ErrWorkspaceMigrationInProgress.
	ag2 := &store.Agent{
		ID:        uuid.New().String(),
		Slug:      "ag-2",
		Name:      "ag-2",
		ProjectID: proj2.ID,
		Phase:     string(state.PhaseStopped),
	}
	if err := s.CreateAgent(ctx, ag2); err != nil {
		t.Fatalf("CreateAgent ag2: %v", err)
	}
	if _, err := srv.beginStartDispatch(ctx, ag2); !errors.Is(err, store.ErrWorkspaceMigrationInProgress) {
		t.Fatalf("beginStartDispatch while claimed: err = %v, want ErrWorkspaceMigrationInProgress", err)
	}
	// Phase must have been rolled back from starting to stopped.
	gotAg2, err := s.GetAgent(ctx, ag2.ID)
	if err != nil || gotAg2.Phase != string(state.PhaseStopped) {
		t.Fatalf("ag2 phase after aborted start = (%q, %v), want stopped", gotAg2.Phase, err)
	}

	// HTTP-level POST /api/v1/agents/{id}/start and POST /api/v1/agents/{id}/reincarnate
	// while a workspace migration claim is active must both return 409 with
	// error.code == "workspace_migration_in_progress", leaving phase stopped.
	disp := newReincarnateTestDispatcher()
	rSrv, rStore, rProj, rBroker := setupReincarnateTestServer(t, disp)
	rAgent := newReincarnateTestAgent(t, rStore, rProj, rBroker, func(a *store.Agent) {
		a.Phase = string(state.PhaseStopped)
	})
	if err := rStore.CreateProjectWorkspaceMigration(ctx, &store.ProjectWorkspaceMigration{
		ProjectID:     rProj.ID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateMoving,
		Step:          store.WorkspaceMigrationStateMoving,
	}); err != nil {
		t.Fatalf("seed claim on rProj: %v", err)
	}

	var apiErrResp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	startRec := doRequest(t, rSrv, http.MethodPost, "/api/v1/agents/"+rAgent.ID+"/start", nil)
	if startRec.Code != http.StatusConflict {
		t.Fatalf("HTTP POST /agents/{id}/start while claimed: status=%d, want 409 (body=%s)", startRec.Code, startRec.Body.String())
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &apiErrResp); err != nil || apiErrResp.Error.Code != "workspace_migration_in_progress" {
		t.Fatalf("HTTP POST /agents/{id}/start error code = %q (err=%v, body=%s), want workspace_migration_in_progress", apiErrResp.Error.Code, err, startRec.Body.String())
	}
	gotRAg, err := rStore.GetAgent(ctx, rAgent.ID)
	if err != nil || gotRAg.Phase != string(state.PhaseStopped) {
		t.Fatalf("rAgent phase after HTTP start 409 = (%q, %v), want stopped", gotRAg.Phase, err)
	}

	apiErrResp.Error.Code = ""
	reincRec := doRequest(t, rSrv, http.MethodPost, "/api/v1/agents/"+rAgent.ID+"/reincarnate", ReincarnateAgentRequest{})
	if reincRec.Code != http.StatusConflict {
		t.Fatalf("HTTP POST /agents/{id}/reincarnate while claimed: status=%d, want 409 (body=%s)", reincRec.Code, reincRec.Body.String())
	}
	if err := json.Unmarshal(reincRec.Body.Bytes(), &apiErrResp); err != nil || apiErrResp.Error.Code != "workspace_migration_in_progress" {
		t.Fatalf("HTTP POST /agents/{id}/reincarnate error code = %q (err=%v, body=%s), want workspace_migration_in_progress", apiErrResp.Error.Code, err, reincRec.Body.String())
	}
}

func TestProjectWorkspaceMigration_RollbackOnFaults(t *testing.T) {
	ctx := context.Background()
	srv, rawStore, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnCommitProjectWorkspaceMigration: func(_ context.Context, _ store.WorkspaceMigrationCommitInput) (*store.Project, *store.ProjectWorkspaceMigration, error) {
				return nil, nil, errors.New("injected commit DB error")
			},
		}
	})
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	proj := &store.Project{
		ID:   uuid.New().String(),
		Name: "Rollback Project",
		Slug: "rollback-proj",
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := rawStore.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "keep.txt"), []byte("stay intact"), 0o644); err != nil {
		t.Fatalf("write keep.txt: %v", err)
	}

	// 1. Fault injected at Move -> rolls back cleanly to failed, workspace untouched.
	srv.workspaceMigrateTestMover = &failMoveMover{moveErr: errors.New("injected move error")}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST move-fault: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	latest, err := rawStore.GetLatestProjectWorkspaceMigration(ctx, proj.ID)
	if err != nil || latest.State != store.WorkspaceMigrationStateFailed || latest.ErrorCode != "move_failed" {
		t.Fatalf("after move fault: latest=(%+v, %v), want failed/move_failed", latest, err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "keep.txt")); err != nil {
		t.Fatalf("workspace lost after move fault: %v", err)
	}

	// 2. Fault injected at Commit -> move succeeds, commit fails, rollback restores workspace!
	srv.workspaceMigrateTestMover = nil
	fault.Arm()

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace-migrations", map[string]any{
		"targetMode": "clone-per-agent",
		"gitRemote":  "https://github.com/org/repo",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST commit-fault: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	latest, err = rawStore.GetLatestProjectWorkspaceMigration(ctx, proj.ID)
	if err != nil || latest.State != store.WorkspaceMigrationStateFailed || latest.ErrorCode != "commit_failed" {
		t.Fatalf("after commit fault: latest=(%+v, %v), want failed/commit_failed", latest, err)
	}
	// Workspace must be restored to original path and orig-workspace must be gone.
	got, err := os.ReadFile(filepath.Join(wsDir, "keep.txt"))
	if err != nil || string(got) != "stay intact" {
		t.Fatalf("workspace not restored after commit rollback: (%q, %v)", string(got), err)
	}
	destDir := filepath.Join(shareRoot, "projects", proj.ID, "shared-dirs", "orig-workspace")
	if _, err := os.Stat(destDir); !os.IsNotExist(err) {
		t.Fatalf("orig-workspace should be gone after rollback, err=%v", err)
	}
	// Claim must be released.
	if _, err := rawStore.GetActiveProjectWorkspaceMigration(ctx, proj.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim not released after rollback: err=%v", err)
	}
}

// perAgentFailDispatcher wraps reincarnateTestDispatcher to inject a start
// failure for one specific agent ID while succeeding for all others.
type perAgentFailDispatcher struct {
	*reincarnateTestDispatcher
	failStartAgentID string
	failStartErr     error
}

func (d *perAgentFailDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if agent != nil && agent.ID == d.failStartAgentID && d.failStartErr != nil {
		return d.failStartErr
	}
	return d.reincarnateTestDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

func setupBatchReincarnateBrokerAndProject(t *testing.T, srv *Server, s store.Store, shareRoot, slug string) (*store.Project, *store.RuntimeBroker, string) {
	t.Helper()
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:           uuid.New().String(),
		Name:         "broker-" + slug,
		Slug:         "broker-" + slug,
		Status:       store.BrokerStatusOnline,
		Endpoint:     "http://127.0.0.1:9999",
		Capabilities: &store.BrokerCapabilities{Sync: true, Attach: true, Reprovision: true},
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("CreateRuntimeBroker: %v", err)
	}

	proj := &store.Project{
		ID:                     uuid.New().String(),
		Name:                   "Project " + slug,
		Slug:                   slug,
		DefaultRuntimeBrokerID: broker.ID,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	if err := s.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  proj.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
	}); err != nil {
		t.Fatalf("AddProjectProvider: %v", err)
	}

	wsDir := filepath.Join(shareRoot, "projects", proj.ID, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("from shared workspace"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	return proj, broker, wsDir
}

func TestProjectWorkspaceMigration_BatchReincarnate(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	shareRoot := configureSharedStorageForMigrationTest(t, srv)
	srv.workspaceMigrateSupportedRuntimes = map[string]bool{"docker": true}
	srv.workspaceMigrateReincarnatePollInterval = 5 * time.Millisecond

	baseDisp := &reincarnateTestDispatcher{}
	disp := &perAgentFailDispatcher{reincarnateTestDispatcher: baseDisp}
	srv.SetDispatcher(disp)

	// --- Scenario A: reincarnate=running + custom preserveAs + post-migration stopped agent reincarnate ---
	projA, brokerA, wsDirA := setupBatchReincarnateBrokerAndProject(t, srv, s, shareRoot, "batch-reinc-a")
	oldStart := time.Now().UTC().Add(-time.Hour)

	agRun1 := &store.Agent{
		ID:              uuid.New().String(),
		Slug:            "runner-1",
		Name:            "runner-1",
		ProjectID:       projA.ID,
		RuntimeBrokerID: brokerA.ID,
		Runtime:         "docker",
		Phase:           string(state.PhaseRunning),
		Generation:      1,
		StartedAt:       oldStart,
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDirA,
			Image:     "scion-agent:test",
		},
	}
	agRun2 := &store.Agent{
		ID:              uuid.New().String(),
		Slug:            "runner-2",
		Name:            "runner-2",
		ProjectID:       projA.ID,
		RuntimeBrokerID: brokerA.ID,
		Runtime:         "docker",
		Phase:           string(state.PhaseRunning),
		Generation:      1,
		StartedAt:       oldStart,
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDirA,
			Image:     "scion-agent:test",
		},
	}
	agStopped := &store.Agent{
		ID:              uuid.New().String(),
		Slug:            "sleeper-1",
		Name:            "sleeper-1",
		ProjectID:       projA.ID,
		RuntimeBrokerID: brokerA.ID,
		Runtime:         "docker",
		Phase:           string(state.PhaseStopped),
		Generation:      1,
		AppliedConfig: &store.AgentAppliedConfig{
			Workspace: wsDirA,
			Image:     "scion-agent:test",
		},
	}
	for _, ag := range []*store.Agent{agRun1, agRun2, agStopped} {
		if err := s.CreateAgent(ctx, ag); err != nil {
			t.Fatalf("CreateAgent %s: %v", ag.Slug, err)
		}
	}

	// Experiment OFF -> POST .../{mid}/reincarnate returns 404.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+uuid.New().String()+"/reincarnate", map[string]any{
		"scope": "running",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST reincarnate while experiment off: status = %d, want 404", rec.Code)
	}

	setServerExperimentDefault(t, srv, experiments.WorkspaceMigration, true)

	// Migrate with reincarnate=running and custom preserveAs="legacy-ws".
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations", map[string]any{
		"targetMode":  "clone-per-agent",
		"gitRemote":   "https://github.com/org/repo",
		"preserveAs":  "legacy-ws",
		"reincarnate": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate(reincarnate=running): status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var migResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &migResp); err != nil {
		t.Fatalf("decode migResp: %v", err)
	}
	if migResp.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("migration state = %q, want completed (error=%s: %s)", migResp.Migration.State, migResp.Migration.ErrorCode, migResp.Migration.ErrorDetail)
	}
	if migResp.Migration.StaleAgentCount != 0 {
		t.Fatalf("staleAgentCount = %d, want 0", migResp.Migration.StaleAgentCount)
	}
	if len(migResp.Migration.Reincarnations) != 2 {
		t.Fatalf("reincarnations len = %d, want 2: %+v", len(migResp.Migration.Reincarnations), migResp.Migration.Reincarnations)
	}

	// Both running agents became generation 2 on a clone with the exact handoff note.
	for _, r := range migResp.Migration.Reincarnations {
		if r.Outcome != store.WorkspaceMigrationReincarnationOutcomeCompleted || r.ReincarnationID == "" {
			t.Fatalf("unexpected reincarnation entry: %+v", r)
		}
		ag := waitForAgentGeneration(t, s, r.AgentID, 2)
		if ag.AppliedConfig == nil || ag.AppliedConfig.GitClone == nil || ag.AppliedConfig.Workspace != "" {
			t.Fatalf("agent %s applied_config not clone-per-agent: %+v", ag.Slug, ag.AppliedConfig)
		}
		reincRec, err := s.GetAgentReincarnation(ctx, r.ReincarnationID)
		if err != nil {
			t.Fatalf("GetAgentReincarnation %s: %v", r.ReincarnationID, err)
		}
		wantNote := workspacemigrate.HandoffNote("legacy-ws", ag.Slug)
		if reincRec.Handoff != wantNote {
			t.Fatalf("agent %s handoff:\n got: %q\nwant: %q", ag.Slug, reincRec.Handoff, wantNote)
		}
	}

	// Pre-existing stopped agent was NOT reincarnated by scope=running, stays gen 1,
	// and CAN be reincarnated after migration via POST .../{mid}/reincarnate {scope: "all"}.
	stoppedAfterMig, err := s.GetAgent(ctx, agStopped.ID)
	if err != nil || stoppedAfterMig.Generation != 1 {
		t.Fatalf("stopped agent after scope=running: gen=%d err=%v, want 1", stoppedAfterMig.Generation, err)
	}
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+migResp.Migration.ID+"/reincarnate", map[string]any{
		"scope": "all",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST reincarnate(all): status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	_ = waitForAgentGeneration(t, s, agStopped.ID, 2)

	// Route validation checks on POST .../{mid}/reincarnate: 405 on GET, 400 on scope=none, 404 on unknown mid.
	if rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+migResp.Migration.ID+"/reincarnate", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET reincarnate: status = %d, want 405", rec.Code)
	}
	if rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+migResp.Migration.ID+"/reincarnate", map[string]any{"scope": "none"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("POST reincarnate(none): status = %d, want 400", rec.Code)
	}
	if rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projA.ID+"/workspace-migrations/"+uuid.New().String()+"/reincarnate", map[string]any{"scope": "running"}); rec.Code != http.StatusNotFound {
		t.Fatalf("POST reincarnate(unknown mid): status = %d, want 404", rec.Code)
	}

	// --- Scenario B: injected reincarnation failure -> completed_with_warnings, project stays migrated ---
	projB, brokerB, wsDirB := setupBatchReincarnateBrokerAndProject(t, srv, s, shareRoot, "batch-reinc-b")
	agGood := &store.Agent{
		ID: uuid.New().String(), Slug: "good-agent", Name: "good-agent",
		ProjectID: projB.ID, RuntimeBrokerID: brokerB.ID, Runtime: "docker",
		Phase: string(state.PhaseRunning), Generation: 1, StartedAt: oldStart,
		AppliedConfig: &store.AgentAppliedConfig{Workspace: wsDirB, Image: "scion-agent:test"},
	}
	agFail := &store.Agent{
		ID: uuid.New().String(), Slug: "bad-agent", Name: "bad-agent",
		ProjectID: projB.ID, RuntimeBrokerID: brokerB.ID, Runtime: "docker",
		Phase: string(state.PhaseRunning), Generation: 1, StartedAt: oldStart,
		AppliedConfig: &store.AgentAppliedConfig{Workspace: wsDirB, Image: "scion-agent:test"},
	}
	for _, ag := range []*store.Agent{agGood, agFail} {
		if err := s.CreateAgent(ctx, ag); err != nil {
			t.Fatalf("CreateAgent %s: %v", ag.Slug, err)
		}
	}
	disp.failStartAgentID = agFail.ID
	disp.failStartErr = errors.New("injected start failure")
	t.Cleanup(func() {
		disp.failStartAgentID = ""
		disp.failStartErr = nil
	})

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projB.ID+"/workspace-migrations", map[string]any{
		"targetMode":  "clone-per-agent",
		"gitRemote":   "https://github.com/org/repo",
		"reincarnate": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate(partial fail): status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var migBResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &migBResp); err != nil {
		t.Fatalf("decode migBResp: %v", err)
	}
	if migBResp.Migration.State != store.WorkspaceMigrationStateCompletedWithWarnings {
		t.Fatalf("migration B state = %q, want completed_with_warnings", migBResp.Migration.State)
	}
	if !strings.Contains(migBResp.Migration.ErrorDetail, "bad-agent") {
		t.Fatalf("migration B errorDetail = %q, want bad-agent", migBResp.Migration.ErrorDetail)
	}
	// Project stays migrated (no rollback).
	projBAfter, err := s.GetProject(ctx, projB.ID)
	if err != nil || projBAfter.SharingMode() != store.SharingModeClonePerAgent {
		t.Fatalf("project B after partial failure: mode=%q err=%v, want clone-per-agent", projBAfter.SharingMode(), err)
	}
	disp.failStartAgentID = ""
	disp.failStartErr = nil

	// --- Scenario C: per-agent permission skip (skipped and reported, not failed) + follow-up /reincarnate ---
	projC, brokerC, wsDirC := setupBatchReincarnateBrokerAndProject(t, srv, s, shareRoot, "batch-reinc-c")
	updaterID := tid("wm-reinc-updater")
	otherID := tid("wm-reinc-other")
	viewerID := tid("wm-reinc-viewer")
	createTestUserWithRole(t, s, updaterID, updaterID+"@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, s, otherID, otherID+"@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	createTestUserWithRole(t, s, viewerID, viewerID+"@example.com", store.UserRoleMember, store.SystemRoleHubMember)
	ensureHubMembership(ctx, s, updaterID)
	ensureHubMembership(ctx, s, otherID)
	ensureHubMembership(ctx, s, viewerID)

	// Grant updaterID project.update on projC via a custom project role (without agent.lifecycle on other users' agents).
	updRole, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.New().String(),
		Name:        "wm-project-updater-" + tid("r"),
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "project.update"},
	})
	if err != nil {
		t.Fatalf("CreateRoleDefinition: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: updRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      updaterID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projC.ID,
		CreatedBy:        updaterID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding: %v", err)
	}
	// Give otherID project-member on projC so agForeign is in good standing
	// when the admin reincarnates it, while updaterID still lacks agent.lifecycle on it.
	memberRD, err := s.GetRoleDefinitionByName(ctx, "project-member", store.RoleScopeProject)
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName project-member: %v", err)
	}
	if _, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      otherID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projC.ID,
		CreatedBy:        otherID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(otherID): %v", err)
	}
	updaterToken, _, _, err := srv.userTokenService.GenerateTokenPair(updaterID, updaterID+"@example.com", "Updater", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(updater): %v", err)
	}
	nonUpdaterToken, _, _, err := srv.userTokenService.GenerateTokenPair(viewerID, viewerID+"@example.com", "Viewer", store.UserRoleMember, ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(viewer): %v", err)
	}

	agOwned := &store.Agent{
		ID: uuid.New().String(), Slug: "owned-agent", Name: "owned-agent",
		ProjectID: projC.ID, RuntimeBrokerID: brokerC.ID, Runtime: "docker",
		Phase: string(state.PhaseRunning), Generation: 1, StartedAt: oldStart,
		OwnerID: updaterID, CreatedBy: updaterID,
		AppliedConfig: &store.AgentAppliedConfig{Workspace: wsDirC, Image: "scion-agent:test"},
	}
	agForeign := &store.Agent{
		ID: uuid.New().String(), Slug: "foreign-agent", Name: "foreign-agent",
		ProjectID: projC.ID, RuntimeBrokerID: brokerC.ID, Runtime: "docker",
		Phase: string(state.PhaseRunning), Generation: 1, StartedAt: oldStart,
		OwnerID: otherID, CreatedBy: otherID,
		AppliedConfig: &store.AgentAppliedConfig{Workspace: wsDirC, Image: "scion-agent:test"},
	}
	for _, ag := range []*store.Agent{agOwned, agForeign} {
		if err := s.CreateAgent(ctx, ag); err != nil {
			t.Fatalf("CreateAgent %s: %v", ag.Slug, err)
		}
	}

	rec = doRequestWithToken(t, srv, updaterToken, http.MethodPost, "/api/v1/projects/"+projC.ID+"/workspace-migrations", map[string]any{
		"targetMode":  "clone-per-agent",
		"gitRemote":   "https://github.com/org/repo",
		"reincarnate": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST migrate(permission skip): status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var migCResp struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &migCResp); err != nil {
		t.Fatalf("decode migCResp: %v", err)
	}
	// Skipped agents are NOT failures: state is completed, agOwned completed, agForeign skipped.
	if migCResp.Migration.State != store.WorkspaceMigrationStateCompleted {
		t.Fatalf("migration C state = %q, want completed (error=%s: %s)", migCResp.Migration.State, migCResp.Migration.ErrorCode, migCResp.Migration.ErrorDetail)
	}
	outcomes := map[string]store.WorkspaceMigrationReincarnation{}
	for _, r := range migCResp.Migration.Reincarnations {
		outcomes[r.AgentID] = r
	}
	if outcomes[agOwned.ID].Outcome != store.WorkspaceMigrationReincarnationOutcomeCompleted {
		t.Fatalf("agOwned outcome = %+v, want completed", outcomes[agOwned.ID])
	}
	if outcomes[agForeign.ID].Outcome != store.WorkspaceMigrationReincarnationOutcomeSkipped {
		t.Fatalf("agForeign outcome = %+v, want skipped", outcomes[agForeign.ID])
	}

	// GET .../latest exposes staleAgentCount=1 and staleAgentIds=[agForeign.ID].
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+projC.ID+"/workspace-migrations/latest", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET latest C: status = %d, want 200", rec.Code)
	}
	var latestC struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &latestC); err != nil {
		t.Fatalf("decode latestC: %v", err)
	}
	if latestC.Migration.StaleAgentCount != 1 || len(latestC.Migration.StaleAgentIDs) != 1 || latestC.Migration.StaleAgentIDs[0] != agForeign.ID {
		t.Fatalf("latestC stale = (%d, %v), want (1, [%s])", latestC.Migration.StaleAgentCount, latestC.Migration.StaleAgentIDs, agForeign.ID)
	}

	// Non-updater user gets 403 on POST .../{mid}/reincarnate.
	if rec := doRequestWithToken(t, srv, nonUpdaterToken, http.MethodPost, "/api/v1/projects/"+projC.ID+"/workspace-migrations/"+migCResp.Migration.ID+"/reincarnate", map[string]any{"scope": "running"}); rec.Code != http.StatusForbidden {
		t.Fatalf("POST reincarnate as non-updater: status = %d, want 403", rec.Code)
	}

	// Admin calls POST .../{mid}/reincarnate {scope: "running"} -> reincarnates agForeign and clears stale count.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projC.ID+"/workspace-migrations/"+migCResp.Migration.ID+"/reincarnate", map[string]any{
		"scope": "running",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST reincarnate as admin: status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var afterAdmin struct {
		Migration store.ProjectWorkspaceMigration `json:"migration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &afterAdmin); err != nil {
		t.Fatalf("decode afterAdmin: %v", err)
	}
	if afterAdmin.Migration.StaleAgentCount != 0 {
		t.Fatalf("afterAdmin staleAgentCount = %d, want 0", afterAdmin.Migration.StaleAgentCount)
	}
	_ = waitForAgentGeneration(t, s, agForeign.ID, 2)
}

func waitForAgentGeneration(t *testing.T, s store.Store, agentID string, wantGen int) *store.Agent {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(time.Second)
	var last *store.Agent
	for {
		ag, err := s.GetAgent(ctx, agentID)
		if err != nil {
			t.Fatalf("GetAgent %s: %v", agentID, err)
		}
		last = ag
		if ag.Generation == wantGen && ag.ReincarnationState == store.ReincarnationStateNone {
			return ag
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent %s did not reach generation=%d reincarnation_state=none within 1s (got gen=%d state=%q)",
				ag.Slug, wantGen, last.Generation, last.ReincarnationState)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClassifyReincarnateHTTPError_NonPermission403IsFailed(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantOutcome string
	}{
		{
			name:        "caller permission forbidden code is skipped",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":"` + ErrCodeForbidden + `","message":"missing agent.lifecycle"}}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeSkipped,
		},
		{
			name:        "caller permission empty code 403 is skipped",
			status:      http.StatusForbidden,
			body:        `{"message":"forbidden"}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeSkipped,
		},
		{
			name:        "broker policy admin_managed_only 403 is failed",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":"` + ErrCodeBrokerPolicyAdminManagedOnly + `","message":"broker is admin-managed only"}}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
		},
		{
			name:        "identity_assign_denied 403 is failed",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":"` + ErrCodeIdentityAssignDenied + `","message":"GCP service account not admissible"}}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
		},
		{
			name:        "conflict 409 is failed",
			status:      http.StatusConflict,
			body:        `{"error":{"code":"conflict","message":"already pending"}}`,
			wantOutcome: store.WorkspaceMigrationReincarnationOutcomeFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, detail := classifyReincarnateHTTPError(tc.status, []byte(tc.body))
			if outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q (detail=%q)", outcome, tc.wantOutcome, detail)
			}
			if detail == "" {
				t.Fatal("expected non-empty detail")
			}
		})
	}
}
