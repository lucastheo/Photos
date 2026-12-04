package httpapi_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lucastheo/photos/internal/adapter/httpapi"
	"github.com/lucastheo/photos/internal/domain"
)

type benchHTTPAuth struct{}

func (benchHTTPAuth) SessionStatus(string) domain.AuthSession {
	return domain.AuthSession{Authenticated: true, AuthDisabled: true}
}

type benchPhotoSearcher struct {
	photos []domain.Photo
	byID   map[string]domain.Photo
}

func newBenchPhotoSearcher(count int) *benchPhotoSearcher {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	photos := make([]domain.Photo, 0, count)
	byID := make(map[string]domain.Photo, count)
	for i := range count {
		id := fmt.Sprintf("http-p-%05d", i)
		p := domain.Photo{
			ID:         id,
			StackKey:   fmt.Sprintf("Trip/photo/img_%05d", i),
			BaseName:   fmt.Sprintf("IMG_%05d", i),
			FolderPath: "Trip",
			MediaType:  domain.MediaTypePhoto,
			Formats:    []domain.MediaFormat{domain.FormatJPG},
			Width:      4000,
			Height:     3000,
			TakenAt:    &now,
			ViewCount:  i % 4,
			EmojiTags:  []string{"❤"},
			Status:     domain.FileStatusActive,
			Files: []domain.PhotoFile{{
				ID:           fmt.Sprintf("http-f-%05d", i),
				PhotoID:      id,
				ContentHash:  "benchthumbhash",
				RelativePath: "Trip/sample.jpg",
				FileName:     "sample.jpg",
				FolderPath:   "Trip",
				Format:       domain.FormatJPG,
				FileSize:     1024,
				Status:       domain.FileStatusActive,
			}},
		}
		if i == 0 {
			p.MediaType = domain.MediaTypeVideo
			p.Formats = []domain.MediaFormat{domain.FormatMP4}
			p.DurationSec = 10.5
			p.Files[0].ContentHash = "benchvideohash"
			p.Files[0].RelativePath = "Trip/clip.mp4"
			p.Files[0].FileName = "clip.mp4"
			p.Files[0].Format = domain.FormatMP4
			p.Files[0].FileSize = 256 * 1024
		}
		photos = append(photos, p)
		byID[id] = p
	}
	return &benchPhotoSearcher{photos: photos, byID: byID}
}

func (b *benchPhotoSearcher) Search(_ context.Context, filter domain.PhotoFilter) (domain.PaginatedPhotos, error) {
	norm, err := filter.NormalizeAndValidate()
	if err != nil {
		return domain.PaginatedPhotos{}, err
	}
	start := min((norm.Page-1)*norm.PageSize, len(b.photos))
	end := min(start+norm.PageSize, len(b.photos))
	return domain.PaginatedPhotos{
		Items:    b.photos[start:end],
		Total:    int64(len(b.photos)),
		Page:     norm.Page,
		PageSize: norm.PageSize,
	}, nil
}

func (b *benchPhotoSearcher) GetByID(_ context.Context, id string) (domain.Photo, error) {
	p, ok := b.byID[id]
	if !ok {
		return domain.Photo{}, domain.ErrPhotoNotFound
	}
	return p, nil
}

func setupHTTPBenchRouter(tb testing.TB) *httpapi.Router {
	tb.Helper()
	libDir := tb.TempDir()
	cacheDir := tb.TempDir()

	if err := os.MkdirAll(filepath.Join(libDir, "Trip"), 0o755); err != nil {
		tb.Fatal(err)
	}
	videoBytes := bytes.Repeat([]byte("0123456789ABCDEF"), 16*1024) // 256 KB
	if err := os.WriteFile(filepath.Join(libDir, "Trip/clip.mp4"), videoBytes, 0o644); err != nil {
		tb.Fatal(err)
	}

	var jpgBuf bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 120, 90))
	for y := range 90 {
		for x := range 120 {
			img.SetNRGBA(x, y, color.NRGBA{R: 120, G: 180, B: 220, A: 255})
		}
	}
	if err := jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 85}); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "benchthumbhash_thumb.jpg"), jpgBuf.Bytes(), 0o644); err != nil {
		tb.Fatal(err)
	}

	searcher := newBenchPhotoSearcher(10_000)
	photoHandler := httpapi.NewPhotoHandler(searcher, nil, nil, nil, libDir, cacheDir)
	return httpapi.NewRouter(httpapi.RouterConfig{
		Auth:         benchHTTPAuth{},
		PhotoHandler: photoHandler,
	})
}

func BenchmarkHTTP_ListPhotos(b *testing.B) {
	rt := setupHTTPBenchRouter(b)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/photos?page=1&page_size=48", nil)
			rec := httptest.NewRecorder()
			rt.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("GET /api/v1/photos status=%d", rec.Code)
			}
		}
	})
}

func BenchmarkHTTP_ThumbnailCached(b *testing.B) {
	rt := setupHTTPBenchRouter(b)
	b.Run("200_ok", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/photos/http-p-00001/thumbnail", nil)
				rec := httptest.NewRecorder()
				rt.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("thumbnail status=%d", rec.Code)
				}
			}
		})
	})

	b.Run("304_etag", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/photos/http-p-00001/thumbnail", nil)
				req.Header.Set("If-None-Match", `"thumb-benchthumbhash"`)
				rec := httptest.NewRecorder()
				rt.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotModified {
					b.Fatalf("thumbnail 304 status=%d", rec.Code)
				}
			}
		})
	})
}

func BenchmarkHTTP_PreviewRange(b *testing.B) {
	rt := setupHTTPBenchRouter(b)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/photos/http-p-00000/preview", nil)
			req.Header.Set("Range", "bytes=0-65535")
			rec := httptest.NewRecorder()
			rt.ServeHTTP(rec, req)
			if rec.Code != http.StatusPartialContent {
				b.Fatalf("preview range status=%d", rec.Code)
			}
		}
	})
}

func TestPerfHTTPAPILatencyBudgets(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping HTTP performance latency assertions in -short mode")
	}

	rt := setupHTTPBenchRouter(t)
	checks := []struct {
		name      string
		path      string
		headers   map[string]string
		wantCode  int
		wantCache string
		wantETag  string
		wantRange string
	}{
		{
			name:     "list_photos_json",
			path:     "/api/v1/photos?page=1&page_size=48",
			wantCode: http.StatusOK,
		},
		{
			name:      "thumbnail_cached_200",
			path:      "/api/v1/photos/http-p-00001/thumbnail",
			wantCode:  http.StatusOK,
			wantCache: "private, max-age=604800, immutable",
			wantETag:  `"thumb-benchthumbhash"`,
		},
		{
			name:      "thumbnail_etag_304",
			path:      "/api/v1/photos/http-p-00001/thumbnail",
			headers:   map[string]string{"If-None-Match": `"thumb-benchthumbhash"`},
			wantCode:  http.StatusNotModified,
			wantCache: "private, max-age=604800, immutable",
			wantETag:  `"thumb-benchthumbhash"`,
		},
		{
			name:      "video_preview_range_206",
			path:      "/api/v1/photos/http-p-00000/preview",
			headers:   map[string]string{"Range": "bytes=0-65535"},
			wantCode:  http.StatusPartialContent,
			wantCache: "private, max-age=604800, immutable",
			wantRange: "bytes 0-65535/262144",
		},
	}

	const iterations = 50
	const p95Budget = 25 * time.Millisecond
	for _, tc := range checks {
		durations := make([]time.Duration, 0, iterations)
		for i := range iterations {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			start := time.Now()
			rt.ServeHTTP(rec, req)
			elapsed := time.Since(start)
			if rec.Code != tc.wantCode {
				t.Fatalf("%s iter %d: status=%d, want %d", tc.name, i, rec.Code, tc.wantCode)
			}
			if i == 0 {
				if tc.wantCache != "" && rec.Header().Get("Cache-Control") != tc.wantCache {
					t.Fatalf("%s: Cache-Control=%q, want %q", tc.name, rec.Header().Get("Cache-Control"), tc.wantCache)
				}
				if tc.wantETag != "" && rec.Header().Get("ETag") != tc.wantETag {
					t.Fatalf("%s: ETag=%q, want %q", tc.name, rec.Header().Get("ETag"), tc.wantETag)
				}
				if tc.wantRange != "" && rec.Header().Get("Content-Range") != tc.wantRange {
					t.Fatalf("%s: Content-Range=%q, want %q", tc.name, rec.Header().Get("Content-Range"), tc.wantRange)
				}
			}
			durations = append(durations, elapsed)
		}
		slices.Sort(durations)
		p95 := durations[(len(durations)*95-1)/100]
		t.Logf("HTTP %-25s p50=%v p95=%v max=%v", tc.name, durations[len(durations)/2], p95, durations[len(durations)-1])
		if p95 >= p95Budget {
			t.Fatalf("HTTP %s p95=%v exceeded budget %v", tc.name, p95, p95Budget)
		}
	}
}
