package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucastheo/photos/internal/adapter/httpapi"
	"github.com/lucastheo/photos/internal/domain"
)

func TestMultiRootHealthStatsAndMediaServing(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	cacheDir := t.TempDir()

	writeFileBytes(t, filepath.Join(dirA, "Trip/cam.jpg"), []byte("cam-bytes"))
	writeFileBytes(t, filepath.Join(dirB, "phone.jpg"), []byte("phone-bytes"))
	writeFileBytes(t, filepath.Join(cacheDir, "h-cam_thumb.jpg"), []byte("thumb-cam"))
	writeFileBytes(t, filepath.Join(cacheDir, "h-phone_thumb.jpg"), []byte("thumb-phone"))

	roots := []domain.LibraryRoot{
		{Name: "camera", Path: dirA},
		{Name: "phone", Path: dirB},
	}

	photoSvc := &fakePhotoServices{
		photo: domain.Photo{
			ID: "p-multi", MediaType: domain.MediaTypePhoto, Status: domain.FileStatusActive,
			Files: []domain.PhotoFile{
				{ID: "f-cam", PhotoID: "p-multi", ContentHash: "h-cam", RelativePath: "camera/Trip/cam.jpg", FileName: "cam.jpg", Format: domain.FormatJPG, Status: domain.FileStatusActive},
				{ID: "f-phone", PhotoID: "p-multi", ContentHash: "h-phone", RelativePath: "phone/phone.jpg", FileName: "phone.jpg", Format: domain.FormatJPG, Status: domain.FileStatusActive},
				{ID: "f-unknown", PhotoID: "p-multi", ContentHash: "h-unk", RelativePath: "other/x.jpg", FileName: "x.jpg", Format: domain.FormatJPG, Status: domain.FileStatusActive},
			},
		},
	}
	syncSvc := &fakeSyncServices{
		stats: domain.LibraryStats{
			TotalPhotos: 5,
			ByFolder: []domain.FolderStat{
				{FolderPath: "camera", Count: 1},
				{FolderPath: "camera/Trip", Count: 2},
				{FolderPath: "phone", Count: 2},
			},
		},
	}

	rt := httpapi.NewRouter(httpapi.RouterConfig{
		Auth:          &fakeAuthSvc{authDisabled: true},
		PhotoHandler:  httpapi.NewPhotoHandler(photoSvc, photoSvc, photoSvc, nil, "", cacheDir).WithLibraryRoots(roots),
		SyncHandler:   httpapi.NewSyncHandler(syncSvc, syncSvc).WithLibraryRoots(roots),
		HealthHandler: httpapi.NewHealthHandler(syncSvc, "", cacheDir).WithLibraryRoots(roots),
	})

	// 1. Originals and thumbnails resolve across both configured roots.
	for _, tc := range []struct {
		url      string
		wantCode int
		wantBody string
	}{
		{url: "/api/v1/photos/p-multi/original?file_id=f-cam", wantCode: http.StatusOK, wantBody: "cam-bytes"},
		{url: "/api/v1/photos/p-multi/original?file_id=f-phone", wantCode: http.StatusOK, wantBody: "phone-bytes"},
		{url: "/api/v1/photos/p-multi/thumbnail?file_id=f-cam", wantCode: http.StatusOK, wantBody: "thumb-cam"},
		{url: "/api/v1/photos/p-multi/thumbnail?file_id=f-phone", wantCode: http.StatusOK, wantBody: "thumb-phone"},
		{url: "/api/v1/photos/p-multi/original?file_id=f-unknown", wantCode: http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rec.Code != tc.wantCode {
			t.Fatalf("GET %s = %d, want %d", tc.url, rec.Code, tc.wantCode)
		}
		if tc.wantBody != "" && rec.Body.String() != tc.wantBody {
			t.Fatalf("GET %s body = %q, want %q", tc.url, rec.Body.String(), tc.wantBody)
		}
	}

	// 2. /api/v1/library/stats includes library_roots with counts and statuses.
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/library/stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /stats = %d, want 200", rec.Code)
	}
	var statsResp httpapi.LibraryStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &statsResp); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if len(statsResp.LibraryRoots) != 2 ||
		statsResp.LibraryRoots[0].Name != "camera" || statsResp.LibraryRoots[0].PhotoCount != 3 || statsResp.LibraryRoots[0].Status != "ok" ||
		statsResp.LibraryRoots[1].Name != "phone" || statsResp.LibraryRoots[1].PhotoCount != 2 || statsResp.LibraryRoots[1].Path != dirB {
		t.Fatalf("unexpected library_roots in stats: %+v", statsResp.LibraryRoots)
	}

	// 3. /api/v1/health reports 200 with root names & statuses (never host paths).
	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), dirA) || strings.Contains(rec.Body.String(), dirB) {
		t.Fatalf("health response leaked filesystem path: %s", rec.Body.String())
	}
	var healthOK httpapi.HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &healthOK); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if len(healthOK.LibraryRoots) != 2 || healthOK.Library != "ok" ||
		healthOK.LibraryRoots[0].Status != "ok" || healthOK.LibraryRoots[1].Status != "ok" {
		t.Fatalf("unexpected health response: %+v", healthOK)
	}

	// 4. Health degrades to 503 when one of two roots becomes unavailable.
	degradedRoots := []domain.LibraryRoot{
		{Name: "camera", Path: dirA},
		{Name: "phone", Path: filepath.Join(t.TempDir(), "missing")},
	}
	rtDegraded := httpapi.NewRouter(httpapi.RouterConfig{
		Auth:          &fakeAuthSvc{authDisabled: true},
		HealthHandler: httpapi.NewHealthHandler(syncSvc, "", cacheDir).WithLibraryRoots(degradedRoots),
	})
	rec = httptest.NewRecorder()
	rtDegraded.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /health degraded = %d, want 503", rec.Code)
	}
	var healthDeg httpapi.HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &healthDeg); err != nil {
		t.Fatalf("unmarshal degraded health: %v", err)
	}
	if healthDeg.Status != "degraded" || healthDeg.Library != "unavailable" ||
		healthDeg.LibraryRoots[0].Status != "ok" || healthDeg.LibraryRoots[1].Status != "unavailable" {
		t.Fatalf("unexpected degraded health response: %+v", healthDeg)
	}

	// 5. Single unnamed root stats uses TotalPhotos.
	unnamedRoot := []domain.LibraryRoot{{Name: "", Path: dirA}}
	rtSingle := httpapi.NewRouter(httpapi.RouterConfig{
		Auth:        &fakeAuthSvc{authDisabled: true},
		SyncHandler: httpapi.NewSyncHandler(syncSvc, syncSvc).WithLibraryRoots(unnamedRoot),
	})
	rec = httptest.NewRecorder()
	rtSingle.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/library/stats", nil))
	var singleStats httpapi.LibraryStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &singleStats); err != nil {
		t.Fatalf("unmarshal single stats: %v", err)
	}
	if len(singleStats.LibraryRoots) != 1 || singleStats.LibraryRoots[0].PhotoCount != 5 {
		t.Fatalf("unexpected single unnamed root stats: %+v", singleStats.LibraryRoots)
	}
}
