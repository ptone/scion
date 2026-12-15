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
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupLocalLinkedGitProject creates a git-backed project provided by an
// embedded broker with a LocalPath pointing at <repo>/.scion on the local
// workspace backend, under an isolated temporary HOME directory.
func setupLocalLinkedGitProject(t *testing.T, name, remote string) (*Server, store.Store, *store.Project, string, string) {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	srv, s := testServer(t)
	ctx := context.Background()

	project := createTestGitProject(t, srv, name, remote)

	broker := &store.RuntimeBroker{
		ID:       tid("local-linked-broker-" + project.Slug),
		Name:     "local-broker",
		Slug:     "local-broker-" + project.Slug,
		Endpoint: "http://localhost:9090",
		Status:   store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	srv.SetEmbeddedBrokerID(broker.ID)

	repoDir := filepath.Join(t.TempDir(), "repo")
	localScion := filepath.Join(repoDir, config.DotScion)
	require.NoError(t, os.MkdirAll(localScion, 0o755))

	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
		LocalPath:  localScion,
	}))

	return srv, s, project, repoDir, tmpHome
}

// TestSharedDirLocal_LinkedProject_ResolvesFromHubRecord verifies that a
// local-backend linked git project resolves, reads, writes, lists, uploads,
// archives, and deletes shared directories strictly under the hub-owned
// project-configs root.
func TestSharedDirLocal_LinkedProject_ResolvesFromHubRecord(t *testing.T) {
	srv, s, project, repoDir, _ := setupLocalLinkedGitProject(t, "Local Linked SD", "github.com/test/local-linked-sd")
	ctx := context.Background()

	addSharedDirToProject(t, srv, project.ID, "artifacts")
	addSharedDirToProject(t, srv, project.ID, "keep")

	updated, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)

	expectedPath, err := projectRecordSharedDirPath(updated, "artifacts")
	require.NoError(t, err)

	res, err := srv.resolveSharedDirPath(ctx, updated, "artifacts")
	require.NoError(t, err)
	assert.Equal(t, expectedPath, res.Path)
	assert.NotEmpty(t, res.LocalAnchorBase)
	assert.NotEmpty(t, res.LocalRelPath)

	// Seed sibling shared dir to confirm deletion is scoped to the target leaf.
	keepPath, err := projectRecordSharedDirPath(updated, "keep")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(keepPath, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(keepPath, "keep.txt"), []byte("stay"), 0o644))

	base := fmt.Sprintf("/api/v1/projects/%s/shared-dirs/artifacts", project.ID)

	// Write file via PUT.
	rec := doRequest(t, srv, http.MethodPut, base+"/files/hello.txt",
		ProjectWorkspaceWriteRequest{Content: "hello-world"})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	gotBytes, err := os.ReadFile(filepath.Join(expectedPath, "hello.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello-world", string(gotBytes))

	// Nothing created under <repo>/shared-dirs.
	_, err = os.Stat(filepath.Join(repoDir, config.SharedDirsSubdir))
	assert.True(t, os.IsNotExist(err), "must not create shared-dirs inside repo workspace")

	// List files via GET.
	rec = doRequest(t, srv, http.MethodGet, base+"/files", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var listResp SharedDirListResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&listResp))
	require.Equal(t, 1, listResp.TotalCount)
	assert.Equal(t, "hello.txt", listResp.Files[0].Path)

	// Download file via GET.
	rec = doRequest(t, srv, http.MethodGet, base+"/files/hello.txt", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, "hello-world", rec.Body.String())

	// Upload file via multipart POST.
	rec = doMultipartRequest(t, srv, http.MethodPost, base+"/files",
		map[string][]byte{"uploaded.txt": []byte("upload-body")})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	upBytes, err := os.ReadFile(filepath.Join(expectedPath, "uploaded.txt"))
	require.NoError(t, err)
	assert.Equal(t, "upload-body", string(upBytes))

	// Download archive via GET.
	rec = doRequest(t, srv, http.MethodGet, base+"/archive", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	require.NoError(t, err)
	var zipNames []string
	for _, zf := range zr.File {
		zipNames = append(zipNames, zf.Name)
	}
	assert.ElementsMatch(t, []string{"hello.txt", "uploaded.txt"}, zipNames)

	// Delete single file via DELETE.
	rec = doRequest(t, srv, http.MethodDelete, base+"/files/hello.txt", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
	_, err = os.Stat(filepath.Join(expectedPath, "hello.txt"))
	assert.True(t, os.IsNotExist(err))

	// Delete shared dir declaration via DELETE; host directory is removed and
	// sibling shared dir remains intact.
	rec = doRequest(t, srv, http.MethodDelete, base, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
	_, err = os.Stat(expectedPath)
	assert.True(t, os.IsNotExist(err), "deleted shared dir leaf should be removed")

	keepContent, err := os.ReadFile(filepath.Join(keepPath, "keep.txt"))
	require.NoError(t, err)
	assert.Equal(t, "stay", string(keepContent))
}

// TestSharedDirLocal_LinkedProject_IgnoresWorkspaceProjectID verifies that
// modifying or removing <repo>/.scion/project-id does not redirect shared-dir
// resolution, file operations, or deletion to another project or to
// <repo>/shared-dirs.
func TestSharedDirLocal_LinkedProject_IgnoresWorkspaceProjectID(t *testing.T) {
	t.Run("modified project-id does not redirect to another project", func(t *testing.T) {
		srv, s, project, repoDir, _ := setupLocalLinkedGitProject(t, "Linked Owner", "github.com/test/linked-owner")
		ctx := context.Background()

		other := createTestGitProject(t, srv, "Other Project", "github.com/test/other-project")
		addSharedDirToProject(t, srv, project.ID, "artifacts")
		addSharedDirToProject(t, srv, other.ID, "artifacts")

		otherPath, err := projectRecordSharedDirPath(other, "artifacts")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(otherPath, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(otherPath, "other.txt"), []byte("OTHER-CANARY"), 0o644))

		// Point workspace-resident project-id at the other project.
		require.NoError(t, config.WriteProjectID(filepath.Join(repoDir, config.DotScion), other.ID))

		updated, err := s.GetProject(ctx, project.ID)
		require.NoError(t, err)

		expectedPath, err := projectRecordSharedDirPath(updated, "artifacts")
		require.NoError(t, err)
		res, err := srv.resolveSharedDirPath(ctx, updated, "artifacts")
		require.NoError(t, err)
		assert.Equal(t, expectedPath, res.Path)
		assert.NotEqual(t, otherPath, res.Path)

		base := fmt.Sprintf("/api/v1/projects/%s/shared-dirs/artifacts", project.ID)

		// Read/list must not see the other project's files.
		rec := doRequest(t, srv, http.MethodGet, base+"/files/other.txt", nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.NotContains(t, rec.Body.String(), "OTHER-CANARY")

		// Write/upload must land in project's own hub-derived dir.
		rec = doRequest(t, srv, http.MethodPut, base+"/files/mine.txt",
			ProjectWorkspaceWriteRequest{Content: "MINE"})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		// Delete shared dir must remove only project's own dir, not other's.
		rec = doRequest(t, srv, http.MethodDelete, base, nil)
		require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

		otherContent, err := os.ReadFile(filepath.Join(otherPath, "other.txt"))
		require.NoError(t, err, "other project's shared dir must remain intact")
		assert.Equal(t, "OTHER-CANARY", string(otherContent))
		_, err = os.Stat(filepath.Join(otherPath, "mine.txt"))
		assert.True(t, os.IsNotExist(err), "nothing may be written to other project's shared dir")
	})

	t.Run("missing project-id does not fall back to workspace shared-dirs", func(t *testing.T) {
		srv, s, project, repoDir, _ := setupLocalLinkedGitProject(t, "Linked No ID", "github.com/test/linked-no-id")
		ctx := context.Background()

		addSharedDirToProject(t, srv, project.ID, "artifacts")

		// Ensure <repo>/.scion/project-id does not exist.
		_ = os.Remove(filepath.Join(repoDir, config.DotScion, "project-id"))

		// Seed a canary under <repo>/shared-dirs/artifacts (or symlink on Unix).
		externalCanary := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(externalCanary, "artifacts"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(externalCanary, "artifacts", "canary.txt"), []byte("REPO-CANARY"), 0o644))
		if runtime.GOOS != "windows" {
			require.NoError(t, os.Symlink(externalCanary, filepath.Join(repoDir, config.SharedDirsSubdir)))
		} else {
			require.NoError(t, os.MkdirAll(filepath.Join(repoDir, config.SharedDirsSubdir, "artifacts"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(repoDir, config.SharedDirsSubdir, "artifacts", "canary.txt"), []byte("REPO-CANARY"), 0o644))
		}

		updated, err := s.GetProject(ctx, project.ID)
		require.NoError(t, err)
		expectedPath, err := projectRecordSharedDirPath(updated, "artifacts")
		require.NoError(t, err)

		res, err := srv.resolveSharedDirPath(ctx, updated, "artifacts")
		require.NoError(t, err)
		assert.Equal(t, expectedPath, res.Path)

		base := fmt.Sprintf("/api/v1/projects/%s/shared-dirs/artifacts", project.ID)

		rec := doRequest(t, srv, http.MethodGet, base+"/files/canary.txt", nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.NotContains(t, rec.Body.String(), "REPO-CANARY")

		rec = doRequest(t, srv, http.MethodPut, base+"/files/own.txt",
			ProjectWorkspaceWriteRequest{Content: "OWN"})
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

		rec = doRequest(t, srv, http.MethodDelete, base, nil)
		require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

		canaryBytes, err := os.ReadFile(filepath.Join(externalCanary, "artifacts", "canary.txt"))
		require.NoError(t, err, "external canary must remain untouched")
		assert.Equal(t, "REPO-CANARY", string(canaryBytes))
		_, err = os.Stat(filepath.Join(externalCanary, "artifacts", "own.txt"))
		assert.True(t, os.IsNotExist(err), "nothing may be written to external canary")
	})
}

// TestSharedDirLocal_NoFollow_RefusesSymlinkAtAnyComponent verifies that
// symlinks at intermediate components (project-configs, <slug>__<id8>,
// shared-dirs) or at the target leaf (<dirName>) are refused on open, read,
// write, upload, archive, and delete, leaving external canary directories
// untouched.
func TestSharedDirLocal_NoFollow_RefusesSymlinkAtAnyComponent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}

	components := []string{
		"project-configs",
		"project-dir",
		"shared-dirs",
		"leaf",
	}

	for _, comp := range components {
		t.Run("symlink_at_"+comp, func(t *testing.T) {
			srv, s, project, _, tmpHome := setupLocalLinkedGitProject(t, "NoFollow "+comp, "github.com/test/nofollow-"+comp)
			ctx := context.Background()

			addSharedDirToProject(t, srv, project.ID, "artifacts")
			updated, err := s.GetProject(ctx, project.ID)
			require.NoError(t, err)

			res, err := srv.resolveSharedDirPath(ctx, updated, "artifacts")
			require.NoError(t, err)

			// Remove any leaf materialized at declaration time so we can plant
			// the symlink at the exact component under test.
			globalDir := filepath.Join(tmpHome, config.GlobalDir)
			configsDir := filepath.Join(globalDir, config.ProjectConfigsDir)
			configRoot, ok := confinedProjectConfigRoot(updated.Slug, updated.ID)
			require.True(t, ok)
			sharedDirsPath := filepath.Join(configRoot, config.SharedDirsSubdir)
			leafPath := filepath.Join(sharedDirsPath, "artifacts")
			require.NoError(t, os.RemoveAll(configsDir))

			// Build an external canary tree matching the suffix below the symlinked
			// component so a symlink-following implementation would reach canary.txt.
			canaryRoot := t.TempDir()
			var (
				symlinkPath     string
				canaryLeafDir   string
				canaryFilePath  string
				parentDirToMake string
			)
			switch comp {
			case "project-configs":
				symlinkPath = configsDir
				parentDirToMake = globalDir
				canaryLeafDir = filepath.Join(canaryRoot, filepath.Base(configRoot), config.SharedDirsSubdir, "artifacts")
			case "project-dir":
				symlinkPath = configRoot
				parentDirToMake = configsDir
				canaryLeafDir = filepath.Join(canaryRoot, config.SharedDirsSubdir, "artifacts")
			case "shared-dirs":
				symlinkPath = sharedDirsPath
				parentDirToMake = configRoot
				canaryLeafDir = filepath.Join(canaryRoot, "artifacts")
			case "leaf":
				symlinkPath = leafPath
				parentDirToMake = sharedDirsPath
				canaryLeafDir = canaryRoot
			}
			require.NoError(t, os.MkdirAll(canaryLeafDir, 0o755))
			canaryFilePath = filepath.Join(canaryLeafDir, "canary.txt")
			require.NoError(t, os.WriteFile(canaryFilePath, []byte("CANARY-SECRET"), 0o644))

			require.NoError(t, os.MkdirAll(parentDirToMake, 0o755))
			require.NoError(t, os.Symlink(canaryRoot, symlinkPath))

			// Direct helper checks: both read-open and create-open refuse symlinks.
			_, openErr := openAnchoredLocalSharedDir(res.LocalAnchorBase, res.LocalRelPath, false)
			require.Error(t, openErr)
			assert.ErrorIs(t, openErr, scionfs.ErrSymlink)

			_, createErr := openAnchoredLocalSharedDir(res.LocalAnchorBase, res.LocalRelPath, true)
			require.Error(t, createErr)
			assert.ErrorIs(t, createErr, scionfs.ErrSymlink)

			// Direct delete helper refuses symlink at intermediate or target component.
			delErr := removeAnchoredLocalSharedDir(res.LocalAnchorBase, res.LocalRelPath)
			require.Error(t, delErr)
			assert.ErrorIs(t, delErr, scionfs.ErrSymlink)

			// HTTP operations must all refuse and never disclose or modify canary.
			base := fmt.Sprintf("/api/v1/projects/%s/shared-dirs/artifacts", project.ID)

			rec := doRequest(t, srv, http.MethodGet, base+"/files", nil)
			assert.NotEqual(t, http.StatusOK, rec.Code, "list must be refused")
			assert.NotContains(t, rec.Body.String(), "canary.txt")

			rec = doRequest(t, srv, http.MethodGet, base+"/files/canary.txt", nil)
			assert.NotEqual(t, http.StatusOK, rec.Code, "download must be refused")
			assert.NotContains(t, rec.Body.String(), "CANARY-SECRET")

			rec = doRequest(t, srv, http.MethodGet, base+"/archive", nil)
			assert.NotEqual(t, http.StatusOK, rec.Code, "archive must be refused")
			assert.NotContains(t, rec.Body.String(), "CANARY-SECRET")

			rec = doRequest(t, srv, http.MethodPut, base+"/files/written.txt",
				ProjectWorkspaceWriteRequest{Content: "OVERWRITE"})
			assert.NotEqual(t, http.StatusOK, rec.Code, "write must be refused")

			rec = doMultipartRequest(t, srv, http.MethodPost, base+"/files",
				map[string][]byte{"uploaded.txt": []byte("UPLOAD")})
			assert.NotEqual(t, http.StatusOK, rec.Code, "upload must be refused")

			// HTTP declaration DELETE must not follow symlink or delete canary.
			rec = doRequest(t, srv, http.MethodDelete, base, nil)
			assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())

			// Verify canary file and directory are completely intact and unmodified.
			got, err := os.ReadFile(canaryFilePath)
			require.NoError(t, err, "canary file must survive untouched")
			assert.Equal(t, "CANARY-SECRET", string(got))
			_, err = os.Stat(filepath.Join(canaryLeafDir, "written.txt"))
			assert.True(t, os.IsNotExist(err), "no file may be written into canary dir")
			_, err = os.Stat(filepath.Join(canaryLeafDir, "uploaded.txt"))
			assert.True(t, os.IsNotExist(err), "no file may be uploaded into canary dir")

			// Verify symlink itself was not removed or retargeted.
			linkTarget, err := os.Readlink(symlinkPath)
			require.NoError(t, err, "symlink should remain untouched when refused")
			assert.Equal(t, canaryRoot, linkTarget)
		})
	}
}

// TestSharedDirLocal_CreateLeaf_RefusesSymlink verifies that declaring a new
// shared directory via POST /shared-dirs does not create a directory through
// a symlinked shared-dirs parent on the local backend.
func TestSharedDirLocal_CreateLeaf_RefusesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}

	srv, _, project, _, _ := setupLocalLinkedGitProject(t, "Create Leaf NoFollow", "github.com/test/create-leaf-nofollow")
	configRoot, ok := confinedProjectConfigRoot(project.Slug, project.ID)
	require.True(t, ok)
	require.NoError(t, os.MkdirAll(configRoot, 0o755))

	canary := t.TempDir()
	require.NoError(t, os.Symlink(canary, filepath.Join(configRoot, config.SharedDirsSubdir)))

	rec := doRequest(t, srv, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/shared-dirs", project.ID),
		map[string]any{"name": "results"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	// Declaration succeeds, but leaf creation must refuse the symlink and
	// never create a directory inside the canary target.
	_, err := os.Stat(filepath.Join(canary, "results"))
	assert.True(t, os.IsNotExist(err), "must not create leaf through symlinked shared-dirs")
}

// TestSharedDirLocal_ScratchpadOps_RefuseIntermediateSymlinkAfterResolve
// verifies that when an intermediate component (project-configs, project dir,
// or shared-dirs) is replaced with a symlink after scratchpad resolution and
// before open, attachment staging write, agent attachment read open, and
// retention sweep all fail closed with scionfs.ErrSymlink while leaving the
// external canary untouched.
func TestSharedDirLocal_ScratchpadOps_RefuseIntermediateSymlinkAfterResolve(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}

	components := []string{
		"project-configs",
		"project-dir",
		"shared-dirs",
	}

	for _, comp := range components {
		t.Run("symlink_at_"+comp, func(t *testing.T) {
			srv, s, project, _, tmpHome := setupLocalLinkedGitProject(
				t, "Scratchpad NoFollow "+comp, "github.com/test/scratchpad-nofollow-"+comp)
			ctx := context.Background()

			// Ensure the scratchpad shared dir is declared.
			updated, err := s.GetProject(ctx, project.ID)
			require.NoError(t, err)
			if _, declErr := projectfs.DeclaredSharedDir(updated.SharedDirs, attachmentSharedDirName, ""); declErr != nil {
				addSharedDirToProject(t, srv, project.ID, attachmentSharedDirName)
				updated, err = s.GetProject(ctx, project.ID)
				require.NoError(t, err)
			}

			// Materialize the real scratchpad directory so resolution succeeds.
			scratchpadPath, err := projectRecordSharedDirPath(updated, attachmentSharedDirName)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(scratchpadPath, 0o755))

			sp := srv.resolveProjectScratchpad(ctx, updated)
			require.NotNil(t, sp, "precondition: scratchpad should resolve before symlink swap")
			st := srv.resolveAttachmentStaging(ctx, updated.ID)
			require.NotNil(t, st, "precondition: attachment staging should resolve before symlink swap")

			// Swap the intermediate component to a symlink pointing at an
			// external canary tree AFTER resolution and BEFORE open.
			globalDir := filepath.Join(tmpHome, config.GlobalDir)
			configsDir := filepath.Join(globalDir, config.ProjectConfigsDir)
			configRoot, ok := confinedProjectConfigRoot(updated.Slug, updated.ID)
			require.True(t, ok)
			sharedDirsPath := filepath.Join(configRoot, config.SharedDirsSubdir)
			require.NoError(t, os.RemoveAll(configsDir))

			canaryRoot := t.TempDir()
			var (
				symlinkPath      string
				parentDirToMake  string
				canaryScratchpad string
			)
			switch comp {
			case "project-configs":
				symlinkPath = configsDir
				parentDirToMake = globalDir
				canaryScratchpad = filepath.Join(canaryRoot, filepath.Base(configRoot), config.SharedDirsSubdir, attachmentSharedDirName)
			case "project-dir":
				symlinkPath = configRoot
				parentDirToMake = configsDir
				canaryScratchpad = filepath.Join(canaryRoot, config.SharedDirsSubdir, attachmentSharedDirName)
			case "shared-dirs":
				symlinkPath = sharedDirsPath
				parentDirToMake = configRoot
				canaryScratchpad = filepath.Join(canaryRoot, attachmentSharedDirName)
			}

			// Seed external canary files for agent read and expired retention sweep.
			require.NoError(t, os.MkdirAll(canaryScratchpad, 0o755))
			agentCanary := filepath.Join(canaryScratchpad, "agent-read.txt")
			require.NoError(t, os.WriteFile(agentCanary, []byte("CANARY-AGENT-READ"), 0o644))

			expiredDir := filepath.Join(canaryScratchpad, projectfs.AttachmentsDir, attachmentStagingSubdir, "old-att")
			require.NoError(t, os.MkdirAll(expiredDir, 0o755))
			expiredFile := filepath.Join(expiredDir, "expired.txt")
			require.NoError(t, os.WriteFile(expiredFile, []byte("CANARY-RETENTION"), 0o644))
			oldTime := time.Now().Add(-48 * time.Hour)
			require.NoError(t, os.Chtimes(expiredFile, oldTime, oldTime))
			require.NoError(t, os.Chtimes(expiredDir, oldTime, oldTime))

			require.NoError(t, os.MkdirAll(parentDirToMake, 0o755))
			require.NoError(t, os.Symlink(canaryRoot, symlinkPath))

			// 1. Staging write must refuse the intermediate symlink.
			_, stageErr := st.stageFrom(func() (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("STAGED-DATA")), nil
			}, "att-1", "staged.txt")
			require.Error(t, stageErr)
			assert.ErrorIs(t, stageErr, scionfs.ErrSymlink)
			_, statErr := os.Stat(filepath.Join(canaryScratchpad, projectfs.AttachmentsDir, attachmentStagingSubdir, "att-1", "staged.txt"))
			assert.True(t, os.IsNotExist(statErr), "staging write must not land in external canary")

			// 2. Agent read open must refuse the intermediate symlink.
			_, agentOpenErr := sp.openRoot(false)
			require.Error(t, agentOpenErr)
			assert.ErrorIs(t, agentOpenErr, scionfs.ErrSymlink)
			agentBytes, err := os.ReadFile(agentCanary)
			require.NoError(t, err)
			assert.Equal(t, "CANARY-AGENT-READ", string(agentBytes))

			// 3. Retention sweep must refuse the intermediate symlink and leave expired canary intact.
			removed, sweepErr := sweepProjectionsForResolution(sp.resolution, time.Now())
			require.Error(t, sweepErr)
			assert.ErrorIs(t, sweepErr, scionfs.ErrSymlink)
			assert.Equal(t, 0, removed)
			expiredBytes, err := os.ReadFile(expiredFile)
			require.NoError(t, err, "retention sweep must not delete external canary")
			assert.Equal(t, "CANARY-RETENTION", string(expiredBytes))

			// Symlink itself must remain untouched.
			linkTarget, err := os.Readlink(symlinkPath)
			require.NoError(t, err)
			assert.Equal(t, canaryRoot, linkTarget)
		})
	}
}

// TestSharedDirLocal_MissingAnchorFailsClosed verifies that local-backend
// shared-dir and scratchpad opens fail closed when hub-owned anchor fields are
// empty rather than falling back to an unanchored open.
func TestSharedDirLocal_MissingAnchorFailsClosed(t *testing.T) {
	srv, _ := testServer(t)
	dir := t.TempDir()
	res := &sharedDirResolution{
		Path:    dir,
		IsLocal: true,
		Resolved: projectfs.Resolved{
			Backend:  projectfs.BackendLocal,
			HostPath: dir,
		},
		Source: sharedDirLayoutLocal,
	}

	_, err := srv.openSharedDirRoot(res, false)
	require.Error(t, err)
	assert.ErrorIs(t, err, scionfs.ErrEscape)

	_, err = srv.openSharedDirRoot(res, true)
	require.Error(t, err)
	assert.ErrorIs(t, err, scionfs.ErrEscape)

	_, err = openScratchpadResolutionRoot(res, false)
	require.Error(t, err)
	assert.ErrorIs(t, err, scionfs.ErrEscape)
}

// TestSharedDirLocal_SymlinkedGlobalDir_SupportedAndConfined verifies that a
// symlinked ~/.scion global directory (a supported host layout) works cleanly
// for local shared-dir resolution, open, write, delete, and scratchpad
// staging/ingest/retention, while symlinks below ~/.scion (project-configs,
// project dir, shared-dirs, or leaf) are still refused.
func TestSharedDirLocal_SymlinkedGlobalDir_SupportedAndConfined(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}

	tmpHome := t.TempDir()
	realGlobal := filepath.Join(t.TempDir(), "real-scion-global")
	require.NoError(t, os.MkdirAll(realGlobal, 0o755))
	require.NoError(t, os.Symlink(realGlobal, filepath.Join(tmpHome, config.GlobalDir)))
	t.Setenv("HOME", tmpHome)

	srv, s := testServer(t)
	ctx := context.Background()

	project := createTestGitProject(t, srv, "Symlink Global SD", "github.com/test/symlink-global-sd")
	broker := &store.RuntimeBroker{
		ID:       tid("symlink-global-broker"),
		Name:     "local-broker",
		Slug:     "local-broker-symlink-global",
		Endpoint: "http://localhost:9090",
		Status:   store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	srv.SetEmbeddedBrokerID(broker.ID)

	localScion := filepath.Join(t.TempDir(), "repo", config.DotScion)
	require.NoError(t, os.MkdirAll(localScion, 0o755))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
		LocalPath:  localScion,
	}))

	// 1. Positive shared-dir lifecycle through symlinked ~/.scion.
	addSharedDirToProject(t, srv, project.ID, "artifacts")
	updated, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)

	res, err := srv.resolveSharedDirPath(ctx, updated, "artifacts")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(tmpHome, config.GlobalDir), res.LocalAnchorBase)
	assert.True(t, strings.HasPrefix(res.LocalRelPath, config.ProjectConfigsDir+"/"))

	base := fmt.Sprintf("/api/v1/projects/%s/shared-dirs/artifacts", project.ID)
	rec := doRequest(t, srv, http.MethodPut, base+"/files/hello.txt",
		ProjectWorkspaceWriteRequest{Content: "through-symlink-global"})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	// Confirm write landed under realGlobal.
	configRoot, ok := confinedProjectConfigRoot(updated.Slug, updated.ID)
	require.True(t, ok)
	realLeaf := filepath.Join(realGlobal, config.ProjectConfigsDir, filepath.Base(configRoot), config.SharedDirsSubdir, "artifacts")
	got, err := os.ReadFile(filepath.Join(realLeaf, "hello.txt"))
	require.NoError(t, err)
	assert.Equal(t, "through-symlink-global", string(got))

	rec = doRequest(t, srv, http.MethodGet, base+"/files/hello.txt", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, "through-symlink-global", rec.Body.String())

	rec = doRequest(t, srv, http.MethodDelete, base, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
	_, err = os.Stat(realLeaf)
	assert.True(t, os.IsNotExist(err), "shared dir leaf should be removed through symlinked global dir")

	// 2. Positive scratchpad staging, agent read open, and retention sweep.
	if _, declErr := projectfs.DeclaredSharedDir(updated.SharedDirs, attachmentSharedDirName, ""); declErr != nil {
		addSharedDirToProject(t, srv, project.ID, attachmentSharedDirName)
		updated, err = s.GetProject(ctx, project.ID)
		require.NoError(t, err)
	}
	realScratchpad := filepath.Join(realGlobal, config.ProjectConfigsDir, filepath.Base(configRoot), config.SharedDirsSubdir, attachmentSharedDirName)
	require.NoError(t, os.MkdirAll(realScratchpad, 0o755))

	sp := srv.resolveProjectScratchpad(ctx, updated)
	require.NotNil(t, sp, "scratchpad must resolve when ~/.scion is a symlink")
	st := srv.resolveAttachmentStaging(ctx, updated.ID)
	require.NotNil(t, st)

	agentPath, err := st.stageFrom(func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("STAGED-OK")), nil
	}, "att-ok", "note.txt")
	require.NoError(t, err)
	assert.Contains(t, agentPath, "note.txt")

	root, err := sp.openRoot(false)
	require.NoError(t, err)
	_ = root.Close()

	_, err = sweepProjectionsForResolution(sp.resolution, time.Now().Add(-time.Hour))
	require.NoError(t, err)

	// 3. Negative: a symlink below ~/.scion (shared-dirs -> canary) is still refused.
	canary := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(canary, attachmentSharedDirName), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(canary, attachmentSharedDirName, "canary.txt"), []byte("CANARY"), 0o644))

	realSharedDirs := filepath.Join(realGlobal, config.ProjectConfigsDir, filepath.Base(configRoot), config.SharedDirsSubdir)
	require.NoError(t, os.RemoveAll(realSharedDirs))
	require.NoError(t, os.Symlink(canary, realSharedDirs))

	_, err = sp.openRoot(false)
	require.Error(t, err)
	assert.ErrorIs(t, err, scionfs.ErrSymlink)

	canaryBytes, err := os.ReadFile(filepath.Join(canary, attachmentSharedDirName, "canary.txt"))
	require.NoError(t, err)
	assert.Equal(t, "CANARY", string(canaryBytes))
}
