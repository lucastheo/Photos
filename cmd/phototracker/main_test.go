package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lucastheo/photos/internal/adapter/httpapi"
	"github.com/lucastheo/photos/internal/adapter/sqlite"
	"github.com/lucastheo/photos/internal/config"
	"github.com/lucastheo/photos/internal/domain"
	"github.com/lucastheo/photos/web"
)

func TestHelpersAndLoggerConfig(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig()
	cfg.LogFormat = "json"
	cfg.LogLevel = "debug"
	if l := newLogger(cfg); l == nil {
		t.Fatal("expected json logger")
	}
	for _, lvl := range []string{"debug", "info", "warn", "error", "unknown"} {
		_ = parseSlogLevel(lvl)
	}
	if got := decodeSecret(""); got != nil {
		t.Fatalf("expected nil for empty secret, got %v", got)
	}
	hex64 := strings.Repeat("ab", 32)
	if got := decodeSecret(hex64); len(got) != 32 {
		t.Fatalf("expected 32 decoded bytes, got %d", len(got))
	}
	if got := decodeSecret("raw-passphrase"); string(got) != "raw-passphrase" {
		t.Fatalf("unexpected raw secret: %q", string(got))
	}
}

func TestApp_Integration_FullConcreteWiringAndGracefulShutdown(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "library")
	cacheDir := filepath.Join(tmp, "cache")
	dbPath := filepath.Join(tmp, "photos.db")

	writeJPEGFixture(t, filepath.Join(libDir, "2026/Trip/IMG_001.jpg"), 320, 240)
	writeJPEGFixture(t, filepath.Join(libDir, "2026/Trip/IMG_002.jpg"), 400, 300)

	// Seed a stale running sync row before app startup to verify RecoverStaleRuns.
	seedDB, err := sqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open seed: %v", err)
	}
	if err := seedDB.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate seed: %v", err)
	}
	syncRepo := sqlite.NewSyncRepository(seedDB.SQL())
	if err := syncRepo.CreateSyncRun(context.Background(), domain.SyncReport{
		ID:     "stale-1",
		Status: domain.SyncStatusRunning,
	}); err != nil {
		t.Fatalf("CreateSyncRun stale: %v", err)
	}
	_ = seedDB.Close()

	cfg := config.DefaultConfig()
	cfg.LibraryPath = libDir
	cfg.DBPath = dbPath
	cfg.CachePath = cacheDir
	cfg.AuthPassword = "app-password"

	staticFS, err := web.DistFS()
	if err != nil {
		t.Fatalf("web.DistFS failed: %v", err)
	}
	app, err := buildApplication(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), staticFS)
	if err != nil {
		t.Fatalf("buildApplication failed: %v", err)
	}

	srv := httptest.NewServer(app.router)
	defer func() {
		srv.Close()
		if err := app.shutdown(); err != nil {
			t.Fatalf("app.shutdown failed: %v", err)
		}
	}()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	client := &http.Client{Jar: jar}

	// Verify embedded SPA routes serve index.html with no-cache and health returns JSON 200.
	for _, spaRoute := range []string{"/", "/library"} {
		spaResp, spaErr := client.Get(srv.URL + spaRoute)
		if spaErr != nil || spaResp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = (%v, %v)", spaRoute, spaResp, spaErr)
		}
		spaBody, _ := io.ReadAll(spaResp.Body)
		_ = spaResp.Body.Close()
		if !strings.Contains(string(spaBody), "<photo-tracker-app>") || spaResp.Header.Get("Cache-Control") != "no-cache" {
			t.Fatalf("GET %s unexpected SPA response (cc=%q)", spaRoute, spaResp.Header.Get("Cache-Control"))
		}
	}

	resp, err := client.Get(srv.URL + "/api/v1/health")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health = (%v, %v)", resp, err)
	}
	_ = resp.Body.Close()

	resp, err = client.Post(srv.URL+"/api/v1/auth/login", "application/json", strings.NewReader(`{"password":"app-password"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /login = (%v, %v)", resp, err)
	}
	_ = resp.Body.Close()

	resp, err = client.Get(srv.URL + "/api/v1/library/sync/status")
	if err != nil {
		t.Fatalf("GET /sync/status: %v", err)
	}
	var staleRep httpapi.SyncReportResponse
	decodeJSONResp(t, resp, &staleRep)
	if staleRep.Status != "failed" || !strings.Contains(staleRep.ErrorMessage, "interrupted") {
		t.Fatalf("expected stale run recovered as failed, got %+v", staleRep)
	}

	// Full sync -> search -> record view -> tag -> thumbnail.
	resp, err = client.Post(srv.URL+"/api/v1/library/sync", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /sync = (%v, %v)", resp, err)
	}
	var syncRep httpapi.SyncReportResponse
	decodeJSONResp(t, resp, &syncRep)
	if syncRep.Status != "completed" || syncRep.AddedCount != 2 {
		t.Fatalf("unexpected sync report: %+v", syncRep)
	}

	resp, err = client.Get(srv.URL + "/api/v1/photos?exact_views=0")
	if err != nil {
		t.Fatalf("GET /photos: %v", err)
	}
	var page httpapi.PaginatedPhotosResponse
	decodeJSONResp(t, resp, &page)
	if page.Total != 2 {
		t.Fatalf("Total = %d, want 2", page.Total)
	}
	photoID := page.Items[0].ID

	resp, err = client.Post(srv.URL+"/api/v1/photos/"+photoID+"/views", "application/json", strings.NewReader(`{"view_id":"app-v1","source":"dwell"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /views = (%v, %v)", resp, err)
	}
	var detail httpapi.PhotoResponse
	decodeJSONResp(t, resp, &detail)
	if detail.ViewCount != 1 {
		t.Fatalf("ViewCount = %d, want 1", detail.ViewCount)
	}

	resp, err = client.Post(srv.URL+"/api/v1/photos/"+photoID+"/tags", "application/json", strings.NewReader(`{"emoji":"⭐"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /tags = (%v, %v)", resp, err)
	}
	decodeJSONResp(t, resp, &detail)
	if !slices.Contains(detail.EmojiTags, "⭐") {
		t.Fatalf("EmojiTags = %v, want ⭐", detail.EmojiTags)
	}

	resp, err = client.Get(srv.URL + detail.ThumbnailURL)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET thumbnail = (%v, %v)", resp, err)
	}
	thumbBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if len(thumbBytes) == 0 {
		t.Fatal("expected non-empty thumbnail JPEG")
	}
}

func decodeJSONResp(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
}

func writeJPEGFixture(t *testing.T, path string, w, h int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x % 255), G: uint8(y % 255), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestApp_Integration_MultiPathLibraryEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	tmp := t.TempDir()
	dirA := filepath.Join(tmp, "cam-dir")
	dirB := filepath.Join(tmp, "phone-dir")
	cacheDir := filepath.Join(tmp, "cache")
	dbPath := filepath.Join(tmp, "photos.db")

	writeJPEGFixture(t, filepath.Join(dirA, "2026/IMG_001.jpg"), 320, 240)
	writeJPEGFixture(t, filepath.Join(dirB, "IMG_002.jpg"), 400, 300)
	// Exact duplicate of dirA's IMG_001.jpg placed in dirB.
	dupBytes, err := os.ReadFile(filepath.Join(dirA, "2026/IMG_001.jpg"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "dup_001.jpg"), dupBytes, 0o600); err != nil {
		t.Fatalf("write dup: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.LibraryPath = "camera=" + dirA + string(os.PathListSeparator) + "phone=" + dirB
	cfg.DBPath = dbPath
	cfg.CachePath = cacheDir
	cfg.AuthDisabled = true

	staticFS, err := web.DistFS()
	if err != nil {
		t.Fatalf("web.DistFS failed: %v", err)
	}
	app, err := buildApplication(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), staticFS)
	if err != nil {
		t.Fatalf("buildApplication failed: %v", err)
	}
	srv := httptest.NewServer(app.router)
	defer func() {
		srv.Close()
		if err := app.shutdown(); err != nil {
			t.Fatalf("app.shutdown failed: %v", err)
		}
	}()

	client := &http.Client{}

	// 1. Health reports both roots ok.
	resp, err := client.Get(srv.URL + "/api/v1/health")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health = (%v, %v)", resp, err)
	}
	var health httpapi.HealthResponse
	decodeJSONResp(t, resp, &health)
	if len(health.LibraryRoots) != 2 || health.LibraryRoots[0].Name != "camera" || health.LibraryRoots[1].Name != "phone" {
		t.Fatalf("unexpected health library_roots: %+v", health.LibraryRoots)
	}

	// 2. Sync indexes 2 logical photos + 1 cross-root duplicate.
	resp, err = client.Post(srv.URL+"/api/v1/library/sync", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /sync = (%v, %v)", resp, err)
	}
	var syncRep httpapi.SyncReportResponse
	decodeJSONResp(t, resp, &syncRep)
	if syncRep.Status != "completed" || syncRep.AddedCount != 2 || syncRep.DuplicateCount != 1 {
		t.Fatalf("unexpected sync report: %+v", syncRep)
	}

	// 3. Stats include library_roots with counts.
	resp, err = client.Get(srv.URL + "/api/v1/library/stats")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /stats = (%v, %v)", resp, err)
	}
	var stats httpapi.LibraryStatsResponse
	decodeJSONResp(t, resp, &stats)
	if len(stats.LibraryRoots) != 2 || stats.DuplicateGroups != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// 4. Filter by root folder ?folder=camera and verify thumbnail/original serving across both roots.
	resp, err = client.Get(srv.URL + "/api/v1/photos?folder=camera")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /photos?folder=camera = (%v, %v)", resp, err)
	}
	var camPage httpapi.PaginatedPhotosResponse
	decodeJSONResp(t, resp, &camPage)
	if camPage.Total != 1 {
		t.Fatalf("camera Total = %d, want 1", camPage.Total)
	}

	resp, err = client.Get(srv.URL + "/api/v1/photos")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /photos = (%v, %v)", resp, err)
	}
	var allPage httpapi.PaginatedPhotosResponse
	decodeJSONResp(t, resp, &allPage)
	if allPage.Total != 2 {
		t.Fatalf("all Total = %d, want 2", allPage.Total)
	}
	for _, item := range allPage.Items {
		for _, mediaURL := range []string{item.ThumbnailURL, item.OriginalURL} {
			mResp, mErr := client.Get(srv.URL + mediaURL)
			if mErr != nil || mResp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s = (%v, %v)", mediaURL, mResp, mErr)
			}
			body, _ := io.ReadAll(mResp.Body)
			_ = mResp.Body.Close()
			if len(body) == 0 {
				t.Fatalf("empty media response for %s", mediaURL)
			}
		}
	}
}
