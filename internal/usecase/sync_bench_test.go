package usecase_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lucastheo/photos/internal/domain"
	"github.com/lucastheo/photos/internal/usecase"
)

func setupFastSkip10kEnv() (*usecase.SyncLibraryUseCase, *fakeMediaScanner) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	store := newBatchFakePhotoStore()
	scanned := make([]domain.ScannedFile, 0, 10_000)

	for i := range 10_000 {
		folder := fmt.Sprintf("2026/Album_%02d", i%25)
		fileName := fmt.Sprintf("IMG_%05d.jpg", i)
		relPath := folder + "/" + fileName
		pid := fmt.Sprintf("p-%05d", i)
		fid := fmt.Sprintf("f-%05d", i)
		store.seedPhoto(domain.Photo{
			ID:         pid,
			StackKey:   domain.ComputeStackKey(folder, domain.MediaTypePhoto, fmt.Sprintf("IMG_%05d", i), domain.FormatJPG),
			BaseName:   fmt.Sprintf("IMG_%05d", i),
			FolderPath: folder,
			MediaType:  domain.MediaTypePhoto,
			Status:     domain.FileStatusActive,
			Files: []domain.PhotoFile{{
				ID:           fid,
				PhotoID:      pid,
				ContentHash:  fmt.Sprintf("h-%05d", i),
				RelativePath: relPath,
				FileName:     fileName,
				FolderPath:   folder,
				Format:       domain.FormatJPG,
				FileSize:     2048,
				ModTime:      now,
				Status:       domain.FileStatusActive,
			}},
		})
		scanned = append(scanned, domain.ScannedFile{
			RelativePath: relPath,
			FileName:     fileName,
			FolderPath:   folder,
			BaseName:     fmt.Sprintf("IMG_%05d", i),
			Format:       domain.FormatJPG,
			MediaType:    domain.MediaTypePhoto,
			FileSize:     2048,
			ModTime:      now,
		})
	}

	scanner := newFakeMediaScanner(scanned, nil)
	uc := usecase.NewSyncLibraryUseCase(store, scanner, nil).WithClock(func() time.Time { return now })
	return uc, scanner
}

func BenchmarkSyncLibraryUseCase_FastSkip10k(b *testing.B) {
	uc, scanner := setupFastSkip10kEnv()
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rep, err := uc.Sync(ctx)
		if err != nil {
			b.Fatalf("Sync failed: %v", err)
		}
		if rep.UnchangedCount != 10_000 || scanner.hashCalls != 0 {
			b.Fatalf("unexpected report=%+v hashCalls=%d", rep, scanner.hashCalls)
		}
	}
}

func TestPerfSyncFastSkip10k(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping performance latency assertions in -short mode")
	}

	uc, scanner := setupFastSkip10kEnv()
	start := time.Now()
	rep, err := uc.Sync(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if rep.UnchangedCount != 10_000 || scanner.hashCalls != 0 {
		t.Fatalf("expected 10000 fast-skipped with 0 hashes, got report=%+v hashCalls=%d", rep, scanner.hashCalls)
	}
	t.Logf("SyncLibraryUseCase 10k fast-skip elapsed=%v", elapsed)
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("10k fast-skip sync took %v, exceeded 500ms budget", elapsed)
	}
}
