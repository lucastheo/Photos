package sqlite_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucastheo/photos/internal/adapter/sqlite"
	"github.com/lucastheo/photos/internal/domain"
)

const benchPhotoCount = 10_000

type benchEnv struct {
	db        *sqlite.DB
	photoRepo *sqlite.PhotoRepository
	viewRepo  *sqlite.ViewRepository
	photoIDs  []string
}

func setupSQLiteBenchEnv(tb testing.TB, count int) *benchEnv {
	tb.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(tb.TempDir(), "bench.db")
	db, err := sqlite.Open(ctx, dbPath)
	if err != nil {
		tb.Fatalf("sqlite.Open failed: %v", err)
	}
	tb.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			tb.Errorf("db.Close failed: %v", closeErr)
		}
	})
	if err := db.Migrate(ctx); err != nil {
		tb.Fatalf("db.Migrate failed: %v", err)
	}

	photoRepo := sqlite.NewPhotoRepository(db.SQL())
	viewRepo := sqlite.NewViewRepository(db.SQL())
	photoIDs := seedBenchPhotos(tb, db, photoRepo, count)
	return &benchEnv{
		db:        db,
		photoRepo: photoRepo,
		viewRepo:  viewRepo,
		photoIDs:  photoIDs,
	}
}

func seedBenchPhotos(tb testing.TB, db *sqlite.DB, repo *sqlite.PhotoRepository, count int) []string {
	tb.Helper()
	ctx := context.Background()
	baseTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	formats := []domain.MediaFormat{domain.FormatJPG, domain.FormatCR3, domain.FormatHEIC, domain.FormatMP4}
	tagSets := [][]string{nil, {"❤️"}, {"❤️", "🏖️"}, {"⭐"}, {"🏖️", "🎉"}}

	photos := make([]domain.Photo, 0, count)
	ids := make([]string, 0, count)
	for i := range count {
		pid := fmt.Sprintf("bench-p-%05d", i)
		ids = append(ids, pid)
		folder := fmt.Sprintf("2026/Album_%02d", i%20)
		baseName := fmt.Sprintf("IMG_%05d", i)
		fmtVal := formats[i%len(formats)]
		mt := domain.MediaTypePhoto
		if fmtVal == domain.FormatMP4 {
			mt = domain.MediaTypeVideo
		}
		taken := baseTime.Add(time.Duration(i) * time.Minute)
		views := i % 5
		var lastViewed *time.Time
		if views > 0 {
			lv := baseTime.Add(time.Duration(i+views) * time.Hour)
			lastViewed = &lv
		}

		files := []domain.PhotoFile{{
			ID:           fmt.Sprintf("bench-f-%05d-a", i),
			PhotoID:      pid,
			ContentHash:  fmt.Sprintf("hash-%05d", i),
			RelativePath: fmt.Sprintf("%s/%s.%s", folder, baseName, string(fmtVal)),
			FileName:     fmt.Sprintf("%s.%s", baseName, string(fmtVal)),
			FolderPath:   folder,
			Format:       fmtVal,
			FileSize:     1024 + int64(i%4096),
			ModTime:      taken,
			Status:       domain.FileStatusActive,
			CreatedAt:    baseTime,
			UpdatedAt:    baseTime,
		}}
		if fmtVal == domain.FormatCR3 {
			files = append(files, domain.PhotoFile{
				ID:           fmt.Sprintf("bench-f-%05d-b", i),
				PhotoID:      pid,
				ContentHash:  fmt.Sprintf("hash-jpg-%05d", i),
				RelativePath: fmt.Sprintf("%s/%s.jpg", folder, baseName),
				FileName:     baseName + ".jpg",
				FolderPath:   folder,
				Format:       domain.FormatJPG,
				FileSize:     512 + int64(i%1024),
				ModTime:      taken,
				Status:       domain.FileStatusActive,
				CreatedAt:    baseTime,
				UpdatedAt:    baseTime,
			})
		}

		var exif domain.EXIFMetadata
		exif.Orientation = 1
		if i%5 < 2 {
			lat := -23.5 + float64(i%100)*0.01
			lng := -46.6 + float64(i%100)*0.01
			exif.GPSLatitude = &lat
			exif.GPSLongitude = &lng
		}

		photos = append(photos, domain.Photo{
			ID:           pid,
			StackKey:     domain.ComputeStackKey(folder, mt, baseName, fmtVal),
			BaseName:     baseName,
			FolderPath:   folder,
			MediaType:    mt,
			Width:        4000,
			Height:       3000,
			TakenAt:      &taken,
			EXIF:         exif,
			ViewCount:    views,
			LastViewedAt: lastViewed,
			EmojiTags:    tagSets[i%len(tagSets)],
			Files:        files,
			Status:       domain.FileStatusActive,
			CreatedAt:    baseTime,
			UpdatedAt:    baseTime,
		})
	}

	if err := repo.CreatePhotosBatch(ctx, photos); err != nil {
		tb.Fatalf("CreatePhotosBatch seed failed: %v", err)
	}
	seedBenchViewsTx(tb, db, photos, baseTime)
	if _, err := db.SQL().ExecContext(ctx, `ANALYZE`); err != nil {
		tb.Fatalf("ANALYZE failed: %v", err)
	}
	return ids
}

func seedBenchViewsTx(tb testing.TB, db *sqlite.DB, photos []domain.Photo, baseTime time.Time) {
	tb.Helper()
	ctx := context.Background()
	tx, err := db.SQL().BeginTx(ctx, nil)
	if err != nil {
		tb.Fatalf("begin seed views tx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO photo_views (view_id, photo_id, viewed_at_unix_ns, source) VALUES (NULL, ?, ?, 'dwell')`)
	if err != nil {
		_ = tx.Rollback()
		tb.Fatalf("prepare seed views stmt: %v", err)
	}
	for idx, p := range photos {
		for v := range p.ViewCount {
			ts := baseTime.Add(time.Duration(idx+v+1) * time.Hour).UnixNano()
			if _, err := stmt.ExecContext(ctx, p.ID, ts); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				tb.Fatalf("insert seed view: %v", err)
			}
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		tb.Fatalf("commit seed views tx: %v", err)
	}
}

func benchFilterMatrix() []struct {
	name   string
	filter domain.PhotoFilter
} {
	exactZero := 0
	minOne := 1
	maxTwo := 2
	hasGPS := true
	minLat, maxLat := -23.4, -22.9
	minLng, maxLng := -46.5, -46.0

	return []struct {
		name   string
		filter domain.PhotoFilter
	}{
		{
			name: "unseen_default",
			filter: domain.PhotoFilter{
				ExactViews: &exactZero,
				SortBy:     domain.SortByViews,
				SortOrder:  domain.SortOrderAsc,
				Page:       1,
				PageSize:   48,
			},
		},
		{
			name: "view_range",
			filter: domain.PhotoFilter{
				MinViews:  &minOne,
				MaxViews:  &maxTwo,
				SortBy:    domain.SortByDateTaken,
				SortOrder: domain.SortOrderDesc,
				Page:      2,
				PageSize:  48,
			},
		},
		{
			name: "emoji_and",
			filter: domain.PhotoFilter{
				EmojiTags: []string{"❤️", "🏖️"},
				SortBy:    domain.SortByViews,
				SortOrder: domain.SortOrderAsc,
				Page:      1,
				PageSize:  48,
			},
		},
		{
			name: "untagged",
			filter: domain.PhotoFilter{
				Untagged:  true,
				SortBy:    domain.SortByViews,
				SortOrder: domain.SortOrderAsc,
				Page:      1,
				PageSize:  48,
			},
		},
		{
			name: "formats_cr3_heic",
			filter: domain.PhotoFilter{
				Formats:   []domain.MediaFormat{domain.FormatCR3, domain.FormatHEIC},
				SortBy:    domain.SortByDateTaken,
				SortOrder: domain.SortOrderDesc,
				Page:      1,
				PageSize:  48,
			},
		},
		{
			name: "folder_prefix",
			filter: domain.PhotoFilter{
				Folder:    "2026/Album_03",
				SortBy:    domain.SortByViews,
				SortOrder: domain.SortOrderAsc,
				Page:      1,
				PageSize:  48,
			},
		},
		{
			name: "has_gps_bbox",
			filter: domain.PhotoFilter{
				HasGPS:    &hasGPS,
				MinLat:    &minLat,
				MaxLat:    &maxLat,
				MinLng:    &minLng,
				MaxLng:    &maxLng,
				SortBy:    domain.SortByDateTaken,
				SortOrder: domain.SortOrderDesc,
				Page:      1,
				PageSize:  48,
			},
		},
		{
			name: "random_seeded",
			filter: domain.PhotoFilter{
				SortBy:   domain.SortByRandom,
				Seed:     42,
				Page:     1,
				PageSize: 48,
			},
		},
	}
}

func BenchmarkPhotoRepository_Search(b *testing.B) {
	env := setupSQLiteBenchEnv(b, benchPhotoCount)
	ctx := context.Background()

	for _, tc := range benchFilterMatrix() {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				res, err := env.photoRepo.Search(ctx, tc.filter)
				if err != nil {
					b.Fatalf("Search(%s) failed: %v", tc.name, err)
				}
				if len(res.Items) == 0 {
					b.Fatalf("Search(%s) returned 0 items", tc.name)
				}
			}
		})
	}
}

func BenchmarkViewRepository_ConcurrentRecordView(b *testing.B) {
	env := setupSQLiteBenchEnv(b, benchPhotoCount)
	ctx := context.Background()
	var seq atomic.Int64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := seq.Add(1)
			pid := env.photoIDs[int(n)%len(env.photoIDs)]
			if _, err := env.viewRepo.RecordView(ctx, domain.ViewEvent{
				ViewID:   fmt.Sprintf("bench-view-%d", n),
				PhotoID:  pid,
				ViewedAt: time.Now().UTC(),
				Source:   domain.ViewSourceDwell,
			}); err != nil {
				b.Fatalf("RecordView failed: %v", err)
			}
		}
	})
}

func TestPerfSQLiteSearchLatencyAndQueryPlans(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping performance latency assertions in -short mode")
	}

	env := setupSQLiteBenchEnv(t, perfSeedCount)
	ctx := context.Background()

	planChecks := []struct {
		name      string
		query     string
		wantSub   string
		forbidSub string
	}{
		{
			name:      "default_views_sort_uses_composite_index_without_temp_sort",
			query:     `EXPLAIN QUERY PLAN SELECT p.id FROM photos p WHERE p.status = 'active' AND p.view_count = 0 ORDER BY p.view_count ASC, p.taken_at_unix DESC, p.id ASC LIMIT 48 OFFSET 0`,
			wantSub:   "idx_photos_status_views_taken",
			forbidSub: "USE TEMP B-TREE FOR ORDER BY",
		},
		{
			name:      "emoji_exists_uses_covering_index",
			query:     `EXPLAIN QUERY PLAN SELECT p.id FROM photos p WHERE p.status = 'active' AND EXISTS (SELECT 1 FROM photo_tags pt WHERE pt.photo_id = p.id AND pt.emoji = '❤') LIMIT 48`,
			wantSub:   "USING COVERING INDEX",
			forbidSub: "SCAN pt",
		},
		{
			name:    "emoji_lookup_uses_tag_index",
			query:   `EXPLAIN QUERY PLAN SELECT pt.photo_id FROM photo_tags pt WHERE pt.emoji = '🏖'`,
			wantSub: "idx_photo_tags_emoji",
		},
		{
			name:    "gps_bbox_uses_gps_index",
			query:   `EXPLAIN QUERY PLAN SELECT p.id FROM photos p WHERE p.status = 'active' AND p.gps_latitude IS NOT NULL AND p.gps_latitude >= -23.4 AND p.gps_latitude <= -22.9 LIMIT 48`,
			wantSub: "idx_photos_gps",
		},
		{
			name:    "folder_filter_uses_folder_index",
			query:   `EXPLAIN QUERY PLAN SELECT p.id FROM photos p WHERE p.status = 'active' AND (p.folder_path = '2026/Album_03' OR (p.folder_path >= '2026/Album_03/' AND p.folder_path < '2026/Album_030')) LIMIT 48`,
			wantSub: "idx_photos_status_folder",
		},
	}

	for _, pc := range planChecks {
		plan := explainQueryPlan(t, env.db, pc.query)
		if !strings.Contains(plan, pc.wantSub) {
			t.Fatalf("%s: expected query plan to reference %q, got:\n%s", pc.name, pc.wantSub, plan)
		}
		if pc.forbidSub != "" && strings.Contains(plan, pc.forbidSub) {
			t.Fatalf("%s: unexpected %q in query plan:\n%s", pc.name, pc.forbidSub, plan)
		}
	}

	for _, tc := range benchFilterMatrix() {
		durations := make([]time.Duration, 0, perfIterations)
		for range perfIterations {
			start := time.Now()
			res, err := env.photoRepo.Search(ctx, tc.filter)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("Search(%s) failed: %v", tc.name, err)
			}
			if len(res.Items) == 0 {
				t.Fatalf("Search(%s) returned 0 items", tc.name)
			}
			durations = append(durations, elapsed)
		}
		slices.Sort(durations)
		p95 := durations[(len(durations)*95-1)/100]
		t.Logf("SQLite %dk Search %-18s p50=%v p95=%v max=%v", perfSeedCount/1000, tc.name, durations[len(durations)/2], p95, durations[len(durations)-1])
		if perfP95Budget > 0 && p95 >= perfP95Budget {
			t.Fatalf("SQLite %dk Search(%s) p95=%v exceeded budget %v", perfSeedCount/1000, tc.name, p95, perfP95Budget)
		}
	}
}

func explainQueryPlan(t *testing.T, db *sqlite.DB, query string) string {
	t.Helper()
	rows, err := db.SQL().QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan EXPLAIN QUERY PLAN: %v", err)
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, "\n")
}
