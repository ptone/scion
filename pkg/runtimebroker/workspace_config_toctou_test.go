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

package runtimebroker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestRunLaunch_TOCTOU_WorkspaceScionCreatedAfterBuildStartContextRefused(t *testing.T) {
	t.Run("changed during claim before marker write", func(t *testing.T) {
		mgr := newAsyncManager()
		srv, rtb := newAsyncTestServer(t, mgr)
		ws := hubWorkspace(t)
		if err := recordWorkspaceConfigState(ws, recordHubID); err != nil {
			t.Fatalf("recordWorkspaceConfigState: %v", err)
		}
		var mu sync.Mutex
		var terminal *hubclient.AgentLaunchReport
		rtb.launchReportFunc = func(req *hubclient.AgentLaunchReport) (*hubclient.AgentLaunchReportResult, error) {
			if claimState(req) {
				// Simulate .scion appearing during the claim round-trip.
				entryDir("")(t, ws)
				return &hubclient.AgentLaunchReportResult{Result: hubclient.AgentLaunchReportResultApplied}, nil
			}
			mu.Lock()
			cp := *req
			terminal = &cp
			mu.Unlock()
			return &hubclient.AgentLaunchReportResult{Result: hubclient.AgentLaunchReportResultApplied}, nil
		}

		rec := newLaunchRecord("L-toctou-claim", "agent-1", store.LaunchKindCreate, "", time.Now().Add(time.Minute), func() {})
		lc := launchCtx{
			req:       CreateAgentRequest{ProjectSlug: "proj", ProjectID: recordHubID},
			projectID: recordHubID,
			opts: api.StartOptions{
				Name:         "agent-1",
				ProjectPath:  ws,
				HubProjectID: recordHubID,
			},
			mgr: mgr,
			key: launchKey{ProjectID: recordHubID, Slug: "agent-1"},
		}

		srv.runLaunch(context.Background(), rec, lc)

		if n := mgr.StartCallCount(); n != 0 {
			t.Fatalf("Manager.Start called %d times, want 0", n)
		}
		mu.Lock()
		got := terminal
		mu.Unlock()
		if got == nil || got.State != hubclient.AgentLaunchReportStateFailed {
			t.Fatalf("terminal report = %+v, want failed", got)
		}
		if !strings.Contains(got.Message, "not in the state the Runtime Broker recorded") {
			t.Errorf("terminal message = %q, want recorded-state refusal", got.Message)
		}
		if strings.Contains(got.Message, ws) {
			t.Errorf("terminal message leaked host path: %q", got.Message)
		}
		// Workspace config record must remain absent (not overwritten).
		if err := checkWorkspaceConfigRecord(ws, recordHubID); err == nil {
			t.Fatal("expected workspace-config-record to still refuse after failed launch")
		}
	})

	t.Run("changed during download before Manager.Start", func(t *testing.T) {
		mgr := newAsyncManager()
		srv, rtb := newAsyncTestServer(t, mgr)
		ws := hubWorkspace(t)
		if err := recordWorkspaceConfigState(ws, recordHubID); err != nil {
			t.Fatalf("recordWorkspaceConfigState: %v", err)
		}
		var mu sync.Mutex
		var terminal *hubclient.AgentLaunchReport
		rtb.launchReportFunc = func(req *hubclient.AgentLaunchReport) (*hubclient.AgentLaunchReportResult, error) {
			if claimState(req) {
				return &hubclient.AgentLaunchReportResult{Result: hubclient.AgentLaunchReportResultApplied}, nil
			}
			mu.Lock()
			cp := *req
			terminal = &cp
			mu.Unlock()
			return &hubclient.AgentLaunchReportResult{Result: hubclient.AgentLaunchReportResultApplied}, nil
		}

		rec := newLaunchRecord("L-toctou-dl", "agent-2", store.LaunchKindCreate, "", time.Now().Add(time.Minute), func() {})
		lc := launchCtx{
			req:       CreateAgentRequest{ProjectSlug: "proj", ProjectID: recordHubID},
			projectID: recordHubID,
			opts: api.StartOptions{
				Name:         "agent-2",
				ProjectPath:  ws,
				HubProjectID: recordHubID,
			},
			mgr: mgr,
			key: launchKey{ProjectID: recordHubID, Slug: "agent-2"},
			downloadWorkspaceFromGCS: func(_ context.Context, _ CreateAgentRequest, opts api.StartOptions) (api.StartOptions, string, string, error) {
				entryDir("")(t, ws)
				return opts, "", "", nil
			},
		}

		srv.runLaunch(context.Background(), rec, lc)

		if n := mgr.StartCallCount(); n != 0 {
			t.Fatalf("Manager.Start called %d times, want 0", n)
		}
		mu.Lock()
		got := terminal
		mu.Unlock()
		if got == nil || got.State != hubclient.AgentLaunchReportStateFailed {
			t.Fatalf("terminal report = %+v, want failed", got)
		}
		if !strings.Contains(got.Message, "not in the state the Runtime Broker recorded") {
			t.Errorf("terminal message = %q, want recorded-state refusal", got.Message)
		}
		if strings.Contains(got.Message, ws) {
			t.Errorf("terminal message leaked host path: %q", got.Message)
		}
	})
}

// toctouStartManager invokes opts.PreProvisionCheck (mirroring real Manager.Start)
// after mutating the workspace, verifying that buildStartContext's chained
// PreProvisionCheck/Checkpoint catches in-flight workspace-config changes and
// maps them to HTTP 409 validation_error across create, start, and restart.
type toctouStartManager struct {
	*hubDefaultsCapturingManager
	beforePreProvision func()
	checkpointCalled   bool
}

func (m *toctouStartManager) Start(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
	if m.beforePreProvision != nil {
		m.beforePreProvision()
	}
	if opts.PreProvisionCheck != nil {
		if err := opts.PreProvisionCheck(ctx); err != nil {
			return nil, err
		}
	}
	if opts.Checkpoint != nil {
		m.checkpointCalled = true
		if err := opts.Checkpoint(ctx, "launching"); err != nil {
			return nil, err
		}
	}
	return m.hubDefaultsCapturingManager.Start(ctx, opts)
}

func TestSyncStartAndRestart_TOCTOU_WorkspaceScionCreatedBeforeStartRefused(t *testing.T) {
	baseSrv, baseMgr := newHubDefaultsWiringServer()
	ws := hubWorkspace(t)

	// Initial provision establishes the workspace-config record as absent.
	postCreateAgent(t, baseSrv, `{"name": "first", "id": "id-first", "slug": "first", "provisionOnly": true,
		"projectId": "`+recordHubID+`", "projectSlug": "proj", "workspaceMode": "shared",
		"config": {"template": "claude", "sharedWorkspace": false}}`)

	if _, err := os.Lstat(filepath.Join(ws, config.DotScion)); !os.IsNotExist(err) {
		t.Fatalf("fixture: expected no .scion entry after initial create, got %v", err)
	}

	// Swap in a manager that creates <ws>/.scion right after buildStartContext
	// releases the workspace lock and before PreProvisionCheck runs.
	toctouMgr := &toctouStartManager{
		hubDefaultsCapturingManager: baseMgr,
	}
	baseSrv.manager = toctouMgr

	t.Run("sync create", func(t *testing.T) {
		clearEntry(t, ws)
		toctouMgr.beforePreProvision = func() { entryDir("")(t, ws) }
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(
			`{"name": "second", "id": "id-second", "slug": "second",
			"projectId": "`+recordHubID+`", "projectSlug": "proj", "workspaceMode": "shared",
			"config": {"template": "claude", "sharedWorkspace": false}}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		baseSrv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not in the state the Runtime Broker recorded") {
			t.Fatalf("create: expected 409 recorded-state refusal, got %d: %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), ws) {
			t.Errorf("create response leaked host path: %s", w.Body.String())
		}
	})

	for _, op := range []string{"start", "restart"} {
		t.Run("sync "+op, func(t *testing.T) {
			clearEntry(t, ws)
			toctouMgr.beforePreProvision = func() { entryDir("")(t, ws) }
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/first/"+op+"?projectId="+recordHubID,
				strings.NewReader(`{"sharedWorkspace": false, "projectSlug": "proj"}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			baseSrv.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not in the state the Runtime Broker recorded") {
				t.Fatalf("%s: expected 409 recorded-state refusal, got %d: %s", op, w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), ws) {
				t.Errorf("%s response leaked host path: %s", op, w.Body.String())
			}
		})
	}
}

func TestVerifyWorkspaceConfigRecordLocked_UnresolvablePathWrapsWithoutHostPath(t *testing.T) {
	srv := newTestServer(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	projectsDir := filepath.Join(home, config.DotScion, config.ProjectsDir)
	if err := os.MkdirAll(projectsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Self-referential symlink causes CanonicalWorkspacePath to fail.
	loopPath := filepath.Join(projectsDir, "loop")
	if err := os.Symlink(loopPath, loopPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	sce := srv.verifyWorkspaceConfigRecordLocked(context.Background(), loopPath, recordHubID, "agent-1", false)
	if sce == nil {
		t.Fatal("expected non-nil startContextError for unresolvable workspace path")
	}
	if sce.Status != http.StatusConflict {
		t.Errorf("status = %d, want %d", sce.Status, http.StatusConflict)
	}
	if strings.Contains(sce.Message, loopPath) || strings.Contains(sce.Message, home) {
		t.Errorf("error message leaked host path: %q", sce.Message)
	}
	ce, ok := workspaceConfigChangedFrom(sce.OriginalErr)
	if !ok {
		t.Fatalf("OriginalErr = %T (%v), want *workspaceConfigChangedError", sce.OriginalErr, sce.OriginalErr)
	}
	if ce.Reason != "the workspace path cannot be resolved" {
		t.Errorf("Reason = %q, want %q", ce.Reason, "the workspace path cannot be resolved")
	}
}
