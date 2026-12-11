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

//go:build unix

package brokerlayout

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func writeTestWorkspaceConfigRecord(t *testing.T, globalDir, wsPath, projectID, kind string) {
	t.Helper()
	recDir := filepath.Join(globalDir, "workspace-config-records")
	if err := os.MkdirAll(recDir, 0o700); err != nil {
		t.Fatal(err)
	}
	canonical := filepath.Clean(wsPath)
	sum := sha256.Sum256([]byte(canonical))
	recPath := filepath.Join(recDir, hex.EncodeToString(sum[:16])+".json")
	data, err := json.Marshal(workspaceConfigRecordJSON{
		Version:      1,
		Path:         canonical,
		HubProjectID: projectID,
		State:        workspaceConfigStateJSON{Kind: kind},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScan_WorkspaceConfigConflictDetectedAsUnrepairable(t *testing.T) {
	const projID = "550e8400-e29b-41d4-a716-446655440000"

	t.Run("absent to directory and absent to symlink detected; matching record clean", func(t *testing.T) {
		globalDir := filepath.Join(t.TempDir(), config.DotScion)
		wsClean := filepath.Join(globalDir, config.ProjectsDir, "proj-clean")
		wsDir := filepath.Join(globalDir, config.ProjectsDir, "proj-dir")
		wsLink := filepath.Join(globalDir, config.ProjectsDir, "proj-link")
		for _, d := range []string{globalDir, filepath.Join(globalDir, config.ProjectsDir), wsClean, wsDir, wsLink} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		writeTestWorkspaceConfigRecord(t, globalDir, wsClean, projID, "absent")
		writeTestWorkspaceConfigRecord(t, globalDir, wsDir, projID, "absent")
		writeTestWorkspaceConfigRecord(t, globalDir, wsLink, projID, "absent")

		// Create unexpected entries on wsDir and wsLink.
		dirScion := filepath.Join(wsDir, config.DotScion)
		if err := os.MkdirAll(filepath.Join(dirScion, "agents", "rogue"), 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "outside")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		linkScion := filepath.Join(wsLink, config.DotScion)
		if err := os.Symlink(target, linkScion); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if rep.HasUnrepairableHost() {
			t.Fatal("HasUnrepairableHost() = true, want false for project-scoped conflicts")
		}

		conflicts := map[string]Finding{}
		for _, f := range rep.Findings {
			if f.Kind == KindWorkspaceConfigConflict {
				conflicts[f.Scope.Slug] = f
			}
		}
		if len(conflicts) != 2 {
			t.Fatalf("got %d workspace_config_conflict findings (%+v), want 2", len(conflicts), conflicts)
		}
		for _, slug := range []string{"proj-dir", "proj-link"} {
			f, ok := conflicts[slug]
			if !ok {
				t.Fatalf("missing conflict finding for %q", slug)
			}
			if f.Disposition != Unrepairable {
				t.Errorf("%s: Disposition = %q, want %q", slug, f.Disposition, Unrepairable)
			}
			if f.Reason != ReasonWorkspaceConfigMismatch {
				t.Errorf("%s: Reason = %q, want %q", slug, f.Reason, ReasonWorkspaceConfigMismatch)
			}
			if f.Scope != ScopeProject(slug) {
				t.Errorf("%s: Scope = %+v, want %+v", slug, f.Scope, ScopeProject(slug))
			}
		}

		// Apply must never mutate or remove <ws>/.scion.
		if _, err := Apply(globalDir, rep); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if _, err := os.Lstat(dirScion); err != nil {
			t.Errorf("Apply mutated directory %s: %v", dirScion, err)
		}
		if _, err := os.Lstat(linkScion); err != nil {
			t.Errorf("Apply mutated symlink %s: %v", linkScion, err)
		}
	})
}
