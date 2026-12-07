package usecase_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lucastheo/photos/internal/domain"
	"github.com/lucastheo/photos/internal/usecase"
)

func TestSyncLibraryUseCase_MultiRootAndAvailabilityGuard(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)

	roots := []domain.LibraryRoot{
		{Name: "camera", Path: "/mnt/cam"},
		{Name: "phone", Path: "/mnt/phone"},
	}

	t.Run("indexes multiple roots, deduplicates across roots, prevents cross-root stacking, and preserves cross-root moves", func(t *testing.T) {
		store := newFakePhotoStore()
		scanned := []domain.ScannedFile{
			{RelativePath: "camera/IMG_001.CR3", Format: domain.FormatCR3, FileSize: 5000, ModTime: now},
			{RelativePath: "phone/IMG_001.jpg", Format: domain.FormatJPG, FileSize: 1200, ModTime: now},
			{RelativePath: "camera/dup.jpg", Format: domain.FormatJPG, FileSize: 900, ModTime: now},
			{RelativePath: "phone/dup.jpg", Format: domain.FormatJPG, FileSize: 900, ModTime: now},
			{RelativePath: "camera/move_me.jpg", Format: domain.FormatJPG, FileSize: 800, ModTime: now},
		}
		hashes := map[string]string{
			"camera/IMG_001.CR3": "h-cr3",
			"phone/IMG_001.jpg":  "h-jpg",
			"camera/dup.jpg":     "h-dup",
			"phone/dup.jpg":      "h-dup",
			"camera/move_me.jpg": "h-move",
		}
		scanner := newFakeMediaScanner(scanned, hashes)
		uc := usecase.NewSyncLibraryUseCase(store, scanner, nil).
			WithLibraryRoots(roots).
			WithClock(testClock(now)).
			WithIDGenerator(testSeqIDs())

		rep, err := uc.Sync(context.Background())
		if err != nil {
			t.Fatalf("first Sync failed: %v", err)
		}
		if rep.AddedCount != 4 || rep.DuplicateCount != 1 || rep.StackedCount != 0 {
			t.Fatalf("unexpected report: %+v", rep)
		}

		var movePhotoID string
		for _, p := range store.photos {
			if p.BaseName == "move_me" {
				movePhotoID = p.ID
				p.ViewCount = 5
				p.EmojiTags = []string{"❤"}
				store.photos[p.ID] = p
			}
		}
		if movePhotoID == "" {
			t.Fatal("move_me photo not found")
		}

		scannedMoved := []domain.ScannedFile{
			{RelativePath: "camera/IMG_001.CR3", Format: domain.FormatCR3, FileSize: 5000, ModTime: now},
			{RelativePath: "phone/IMG_001.jpg", Format: domain.FormatJPG, FileSize: 1200, ModTime: now},
			{RelativePath: "camera/dup.jpg", Format: domain.FormatJPG, FileSize: 900, ModTime: now},
			{RelativePath: "phone/dup.jpg", Format: domain.FormatJPG, FileSize: 900, ModTime: now},
			{RelativePath: "phone/archive/move_me.jpg", Format: domain.FormatJPG, FileSize: 800, ModTime: later},
		}
		scanner2 := newFakeMediaScanner(scannedMoved, map[string]string{
			"phone/archive/move_me.jpg": "h-move",
		})
		uc2 := usecase.NewSyncLibraryUseCase(store, scanner2, nil).
			WithLibraryRoots(roots).
			WithClock(testClock(later))

		rep2, err := uc2.Sync(context.Background())
		if err != nil {
			t.Fatalf("second Sync failed: %v", err)
		}
		if rep2.MovedCount != 1 || rep2.UnchangedCount != 4 || rep2.MissingCount != 0 {
			t.Fatalf("unexpected move report: %+v", rep2)
		}
		movedPhoto, err := store.GetByID(context.Background(), movePhotoID)
		if err != nil {
			t.Fatalf("GetByID failed: %v", err)
		}
		if movedPhoto.ViewCount != 5 || len(movedPhoto.EmojiTags) != 1 || movedPhoto.Files[0].RelativePath != "phone/archive/move_me.jpg" {
			t.Fatalf("moved photo lost state or path: %+v", movedPhoto)
		}
	})

	t.Run("per-root availability guard aborts when one root yields 0 files while active records exist", func(t *testing.T) {
		store := newFakePhotoStore()
		store.seedPhoto(domain.Photo{
			ID: "p-cam", StackKey: "camera/photo/a", BaseName: "a", FolderPath: "camera",
			MediaType: domain.MediaTypePhoto, Status: domain.FileStatusActive,
			Files: []domain.PhotoFile{{
				ID: "f-cam", PhotoID: "p-cam", ContentHash: "hcam",
				RelativePath: "camera/a.jpg", FileName: "a.jpg", FolderPath: "camera",
				Format: domain.FormatJPG, FileSize: 100, ModTime: now, Status: domain.FileStatusActive,
			}},
		})
		store.seedPhoto(domain.Photo{
			ID: "p-phone", StackKey: "phone/photo/b", BaseName: "b", FolderPath: "phone",
			MediaType: domain.MediaTypePhoto, Status: domain.FileStatusActive,
			Files: []domain.PhotoFile{{
				ID: "f-phone", PhotoID: "p-phone", ContentHash: "hphone",
				RelativePath: "phone/b.jpg", FileName: "b.jpg", FolderPath: "phone",
				Format: domain.FormatJPG, FileSize: 100, ModTime: now, Status: domain.FileStatusActive,
			}},
		})

		scanner := newFakeMediaScanner([]domain.ScannedFile{
			{RelativePath: "camera/a.jpg", Format: domain.FormatJPG, FileSize: 100, ModTime: now},
		}, nil)
		uc := usecase.NewSyncLibraryUseCase(store, scanner, nil).WithLibraryRoots(roots)

		_, err := uc.Sync(context.Background())
		if !errors.Is(err, domain.ErrLibraryUnavailable) {
			t.Fatalf("expected ErrLibraryUnavailable, got %v", err)
		}
		if store.markMissingCalled != 0 {
			t.Fatalf("expected 0 MarkFilesMissing calls, got %d", store.markMissingCalled)
		}
	})

	t.Run("brand new empty root succeeds when it has zero active records", func(t *testing.T) {
		store := newFakePhotoStore()
		store.seedPhoto(domain.Photo{
			ID: "p-cam", StackKey: "camera/photo/a", BaseName: "a", FolderPath: "camera",
			MediaType: domain.MediaTypePhoto, Status: domain.FileStatusActive,
			Files: []domain.PhotoFile{{
				ID: "f-cam", PhotoID: "p-cam", ContentHash: "hcam",
				RelativePath: "camera/a.jpg", FileName: "a.jpg", FolderPath: "camera",
				Format: domain.FormatJPG, FileSize: 100, ModTime: now, Status: domain.FileStatusActive,
			}},
		})
		threeRoots := append(slices.Clone(roots), domain.LibraryRoot{Name: "empty-new", Path: "/mnt/new"})
		scanner := newFakeMediaScanner([]domain.ScannedFile{
			{RelativePath: "camera/a.jpg", Format: domain.FormatJPG, FileSize: 100, ModTime: now},
		}, nil)
		uc := usecase.NewSyncLibraryUseCase(store, scanner, nil).WithLibraryRoots(threeRoots)

		rep, err := uc.Sync(context.Background())
		if err != nil {
			t.Fatalf("expected sync with new empty root to succeed, got %v", err)
		}
		if rep.UnchangedCount != 1 {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})
}
