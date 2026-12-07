package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-beagle/awecloud-signaling-server/internal/server/db"
	"github.com/open-beagle/awecloud-signaling-server/internal/server/model"
	"github.com/open-beagle/awecloud-signaling-server/internal/server/service"
)

func TestBuildArtifactUsesSizeAndSHA256(t *testing.T) {
	artifact, err := buildArtifact(ArtifactInput{
		OS: "linux", Arch: "amd64", Role: "app", PackageType: "binary",
		Filename: "signal_app", DownloadURL: "https://artifacts.example/signal_app", Size: 128,
		SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	require.NoError(t, err)
	require.Equal(t, int64(128), artifact.Size)
	require.Equal(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", artifact.SHA256)
}

func TestBuildArtifactAcceptsMacInstallerOnly(t *testing.T) {
	input := ArtifactInput{
		OS: "darwin", Arch: "arm64", Role: "installer", PackageType: "installer",
		Filename: "signal_desktop-1.0.199-darwin-arm64.pkg", DownloadURL: "https://artifacts.example/signal_desktop-1.0.199-darwin-arm64.pkg", Size: 128,
		SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	artifact, err := buildArtifact(input)
	require.NoError(t, err)
	require.Equal(t, "installer", artifact.Role)

	input.OS = "linux"
	_, err = buildArtifact(input)
	require.ErrorContains(t, err, "macOS 完整安装包")
	input.OS = "darwin"
	input.PackageType = "zip"
	_, err = buildArtifact(input)
	require.ErrorContains(t, err, "macOS 完整安装包")
}

func TestInternalMacReleaseCanBeCreatedPublishedAndFetched(t *testing.T) {
	setupTestDB(t)
	api := NewUpdaterAPI()
	input := CreateReleaseRequest{
		Component: "desktop", Version: "1.0.199", Channel: "dev", CommitID: "0123456789abcdef0123456789abcdef01234567",
		Artifacts: []ArtifactInput{
			{OS: "darwin", Arch: "arm64", Role: "app", PackageType: "zip", Filename: "app.zip", DownloadURL: "https://artifacts.example/app.zip", Size: 10, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
			{OS: "darwin", Arch: "arm64", Role: "installer", PackageType: "installer", Filename: "app.pkg", DownloadURL: "https://artifacts.example/app.pkg", Size: 20, SHA256: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"},
		},
	}
	body, err := json.Marshal(input)
	require.NoError(t, err)
	created := httptest.NewRecorder()
	createContext, _ := gin.CreateTestContext(created)
	createContext.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/updater/releases", bytes.NewReader(body))
	createContext.Request.Header.Set("Content-Type", "application/json")
	api.CreateRelease(createContext)
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())

	var release model.Release
	require.NoError(t, db.DB.Where("component = ? AND version = ?", model.ComponentDesktop, "v1.0.199").First(&release).Error)
	published := httptest.NewRecorder()
	publishContext, _ := gin.CreateTestContext(published)
	publishContext.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/updater/releases/"+release.ID+"/publish", nil)
	publishContext.Params = gin.Params{{Key: "id", Value: release.ID}}
	api.PublishRelease(publishContext)
	require.Equal(t, http.StatusOK, published.Code, published.Body.String())

	manifest := httptest.NewRecorder()
	manifestContext, _ := gin.CreateTestContext(manifest)
	manifestContext.Request = httptest.NewRequest(http.MethodGet, "/api/v1/public/updater/manifest?component=desktop&os=darwin&arch=arm64&channel=dev", nil)
	api.GetPublicManifest(manifestContext)
	require.Equal(t, http.StatusOK, manifest.Code, manifest.Body.String())
	var payload ManifestPayload
	require.NoError(t, json.Unmarshal(manifest.Body.Bytes(), &payload))
	require.Equal(t, "dev", payload.Release.Channel)
	require.Equal(t, "1.0.199", payload.Release.Version)
	require.Equal(t, "app.pkg", payload.Artifacts.Installer.Filename)
}

func TestPublishReleaseDoesNotRequireSigningKey(t *testing.T) {
	database := setupTestDB(t)

	release := model.Release{
		ID: uuid.NewString(), Component: model.ComponentDesktop, Version: "v1.0.0",
		CommitID: "0123456789abcdef0123456789abcdef01234567", Channel: "stable", Status: model.ReleaseStatusDraft,
	}
	require.NoError(t, database.Create(&release).Error)
	require.NoError(t, database.Create(&model.Artifact{
		ID: uuid.NewString(), ReleaseID: release.ID, OS: "windows", Arch: "amd64", Role: "app",
		PackageType: "binary", Filename: "signal_desktop.exe", DownloadURL: "https://artifacts.example/signal_desktop.exe",
		Size: 128, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Status: model.ArtifactStatusAvailable,
	}).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	ctx.Params = gin.Params{{Key: "id", Value: release.ID}}
	NewUpdaterAPI().PublishRelease(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.NoError(t, database.First(&release, "id = ?", release.ID).Error)
	require.Equal(t, model.ReleaseStatusPublished, release.Status)
}

func TestListReleasesIncludesArtifactCount(t *testing.T) {
	database := setupTestDB(t)
	release := model.Release{
		ID: uuid.NewString(), Component: model.ComponentAgent, Version: "v1.0.2",
		CommitID: "0123456789abcdef0123456789abcdef01234567", Channel: "stable", Status: model.ReleaseStatusPublished,
	}
	require.NoError(t, database.Create(&release).Error)
	for _, arch := range []string{"amd64", "arm64"} {
		require.NoError(t, database.Create(&model.Artifact{
			ID: uuid.NewString(), ReleaseID: release.ID, OS: "linux", Arch: arch, Role: "app",
			PackageType: "binary", Filename: "signal_agent_" + arch, DownloadURL: "https://artifacts.example/signal_agent_" + arch,
			Size: 128, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Status: model.ArtifactStatusAvailable,
		}).Error)
	}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/updater/releases?component=agent", nil)
	NewUpdaterAPI().ListReleases(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"artifact_count":2`)
}

func TestSyncCatalogRequiresConfiguration(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/updater/sync", nil)

	NewUpdaterAPI().SyncCatalog(ctx)

	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
}

func TestUpdaterTaskErrorReportsManualBootstrapForLegacyUpdater(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	NewUpdaterAPI().writeTaskError(ctx, service.ErrUpdaterProtocolUnsupported)

	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Contains(t, recorder.Body.String(), "当前节点需要先手工引导到 Updater v2")
}

func TestSyncCatalogReturnsCreatedReleaseCount(t *testing.T) {
	database := setupTestDB(t)
	manifest, err := json.Marshal(service.UpdaterCatalogManifest{
		SchemaVersion: 1,
		PublishedAt:   time.Date(2026, 8, 9, 8, 0, 0, 0, time.UTC),
		Release: service.UpdaterCatalogRelease{
			Component:  model.ComponentAgent,
			Version:    "v1.0.0",
			CommitID:   "0123456789abcdef0123456789abcdef01234567",
			CommitDate: time.Date(2026, 8, 8, 15, 42, 6, 0, time.UTC),
			Channel:    "stable",
		},
		Artifacts: []service.UpdaterCatalogArtifact{{
			OS: "linux", Arch: "amd64", Role: "app", PackageType: "binary", Filename: "signal_agent",
			DownloadURL: "https://minio.example/vscode/awecloud-signaling/agent/artifacts/linux/amd64/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef/signal_agent",
			Size:        128,
			SHA256:      "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		}},
	})
	require.NoError(t, err)
	catalog, err := service.NewUpdaterCatalogServiceWithStore(database, updaterCatalogAPIStore{manifest: manifest}, "https://minio.example/vscode/awecloud-signaling")
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/updater/sync", nil)
	updaterAPI := NewUpdaterAPI()
	updaterAPI.SetCatalog(catalog)
	updaterAPI.SyncCatalog(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"created":1`)
}

type updaterCatalogAPIStore struct {
	manifest []byte
}

func (s updaterCatalogAPIStore) ListManifestKeys(context.Context) ([]string, error) {
	return []string{"https://minio.example/vscode/awecloud-signaling/updater/releases/agent/release.json"}, nil
}

func (s updaterCatalogAPIStore) ReadManifest(context.Context, string) ([]byte, error) {
	return s.manifest, nil
}
