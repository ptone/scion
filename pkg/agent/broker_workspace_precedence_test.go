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

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func setupBrokerWorkspaceAgentFixture(t *testing.T, slug, projectID string) (wsPath, extRoot, extScionDir string) {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	globalScionDir := filepath.Join(tmpHome, config.DotScion)
	hcDir := filepath.Join(globalScionDir, "harness-configs", "test-harness")
	if err := os.MkdirAll(hcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"),
		[]byte("harness: gemini\nuser: scion\nimage: test-image:latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tplDir := filepath.Join(globalScionDir, "templates", "default")
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.json"),
		[]byte(`{"default_harness_config": "test-harness"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	wsPath = filepath.Join(tmpHome, ".scion", "projects", slug)
	if err := os.MkdirAll(wsPath, 0o755); err != nil {
		t.Fatal(err)
	}
	recPath, err := config.BrokerWorkspaceRecordPath(slug)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WriteWorkspaceRecord(recPath, projectID); err != nil {
		t.Fatal(err)
	}
	extRoot, ok := config.ConfinedProjectConfigRoot(slug, projectID)
	if !ok {
		t.Fatalf("ConfinedProjectConfigRoot(%q, %q) failed", slug, projectID)
	}
	extScionDir = filepath.Join(extRoot, config.DotScion)
	if err := os.MkdirAll(filepath.Join(extScionDir, "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(extScionDir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	return wsPath, extRoot, extScionDir
}

func TestHostStateRootFor_BrokerWorkspaceWinsOverInWorkspaceScionDir(t *testing.T) {
	const projectID = "c8259206-1111-2222-3333-444444444444"
	const otherID = "d9259206-1111-2222-3333-444444444444"

	t.Run("directory at workspace .scion", func(t *testing.T) {
		wsPath, extRoot, _ := setupBrokerWorkspaceAgentFixture(t, "demo", projectID)
		if err := os.MkdirAll(filepath.Join(wsPath, config.DotScion), 0o755); err != nil {
			t.Fatal(err)
		}

		got, err := HostStateRootFor(RunOwnerTarget{
			ProjectPath:  wsPath,
			AgentName:    "worker-1",
			HubProjectID: projectID,
		})
		if err != nil {
			t.Fatalf("HostStateRootFor: %v", err)
		}
		if got != extRoot {
			t.Fatalf("HostStateRootFor = %q, want %q", got, extRoot)
		}

		if _, err := HostStateRootFor(RunOwnerTarget{
			ProjectPath:  wsPath,
			AgentName:    "worker-1",
			HubProjectID: otherID,
		}); err == nil {
			t.Fatal("expected error for mismatched HubProjectID, got nil")
		}
	})

	t.Run("symlink at workspace .scion", func(t *testing.T) {
		wsPath, extRoot, _ := setupBrokerWorkspaceAgentFixture(t, "demo", projectID)
		target := filepath.Join(t.TempDir(), "target")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(wsPath, config.DotScion)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		got, err := HostStateRootFor(RunOwnerTarget{
			ProjectPath:  wsPath,
			AgentName:    "worker-1",
			HubProjectID: projectID,
		})
		if err != nil {
			t.Fatalf("HostStateRootFor: %v", err)
		}
		if got != extRoot {
			t.Fatalf("HostStateRootFor = %q, want %q", got, extRoot)
		}
	})
}

func TestProvisionAgent_BrokerWorkspaceIgnoresInWorkspaceScionDir(t *testing.T) {
	const projectID = "c8259206-1111-2222-3333-444444444444"
	wsPath, _, extScionDir := setupBrokerWorkspaceAgentFixture(t, "demo", projectID)

	// Place a directory at <ws>/.scion before ProvisionAgent runs.
	inWorkspaceScion := filepath.Join(wsPath, config.DotScion)
	if err := os.MkdirAll(inWorkspaceScion, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := api.ContextWithHubProjectID(api.ContextWithBrokerMode(context.Background()), projectID)
	agentHome, _, _, err := ProvisionAgent(ctx, "worker-1", "default", "", "", wsPath, "", "", "", wsPath)
	if err != nil {
		t.Fatalf("ProvisionAgent: %v", err)
	}

	wantAgentDir := filepath.Join(extScionDir, "agents", "worker-1")
	wantAgentHome := filepath.Join(wantAgentDir, "home")
	if agentHome != wantAgentHome {
		t.Errorf("agentHome = %q, want %q", agentHome, wantAgentHome)
	}
	if _, err := os.Stat(filepath.Join(wantAgentDir, "scion-agent.json")); err != nil {
		t.Errorf("expected external scion-agent.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(inWorkspaceScion, "agents")); !os.IsNotExist(err) {
		t.Errorf("expected no agents directory under workspace .scion, stat err = %v", err)
	}
}

func TestStart_PreProvisionCheckStopsBeforeGetAgent(t *testing.T) {
	f := newSharedDirStorageRunFixture(t)
	f.writeGlobalSettings(t, "")

	sentinel := errors.New("pre-provision verification refused")
	ran := false
	mockRT := &runtime.MockRuntime{
		NameFunc: func() string { return "docker" },
		RunFunc: func(ctx context.Context, config runtime.RunConfig) (string, error) {
			ran = true
			return "mock-id", nil
		},
	}
	mgr := NewManager(mockRT)
	_, err := mgr.Start(context.Background(), api.StartOptions{
		Name:        "check-agent",
		ProjectPath: f.projectScionDir,
		NoAuth:      true,
		PreProvisionCheck: func(ctx context.Context) error {
			return sentinel
		},
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Start err = %v, want %v", err, sentinel)
	}
	if ran {
		t.Fatal("Runtime.Run should not be called when PreProvisionCheck fails")
	}
}
