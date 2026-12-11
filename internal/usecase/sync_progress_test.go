package usecase_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucastheo/photos/internal/domain"
	"github.com/lucastheo/photos/internal/usecase"
)

type controllableClock struct {
	ns atomic.Int64
}

func newControllableClock(t0 time.Time) *controllableClock {
	c := &controllableClock{}
	c.ns.Store(t0.UTC().UnixNano())
	return c
}

func (c *controllableClock) Now() time.Time {
	return time.Unix(0, c.ns.Load()).UTC()
}

func (c *controllableClock) Advance(d time.Duration) {
	c.ns.Add(d.Nanoseconds())
}

type progressScannerFake struct {
	*fakeMediaScanner
	walkProgressHook func(ctx context.Context, onFile func(string))
	hashProgressHook func(ctx context.Context, files []domain.ScannedFile, onBytes func(int64), onFileDone func(string))
}

func (s *progressScannerFake) WalkWithProgress(ctx context.Context, onFile func(relativePath string)) ([]domain.ScannedFile, error) {
	if s.walkProgressHook != nil {
		s.walkProgressHook(ctx, onFile)
	}
	files, err := s.Walk(ctx)
	if err != nil {
		return nil, err
	}
	if s.walkProgressHook == nil && onFile != nil {
		for _, f := range files {
			onFile(f.RelativePath)
		}
	}
	return files, nil
}

func (s *progressScannerFake) HashFilesWithProgress(
	ctx context.Context,
	files []domain.ScannedFile,
	onBytes func(int64),
	onFileDone func(string),
) ([]domain.ScannedFile, error) {
	if s.hashProgressHook != nil {
		s.hashProgressHook(ctx, files, onBytes, onFileDone)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	out, err := s.HashFiles(ctx, files)
	if err != nil {
		return nil, err
	}
	if s.hashProgressHook == nil {
		for _, f := range out {
			if onBytes != nil {
				onBytes(f.FileSize)
			}
			if onFileDone != nil {
				onFileDone(f.RelativePath)
			}
		}
	}
	return out, nil
}

type blockingPreviewFake struct {
	*fakePreviewExtractor
	onEnsure func(ctx context.Context, relativePath string) error
}

func (p *blockingPreviewFake) EnsureCache(
	ctx context.Context,
	relativePath, contentHash string,
	format domain.MediaFormat,
	orientation int,
) error {
	if p.onEnsure != nil {
		if err := p.onEnsure(ctx, relativePath); err != nil {
			return err
		}
	}
	return p.fakePreviewExtractor.EnsureCache(ctx, relativePath, contentHash, format, orientation)
}

func TestSyncLibraryUseCase_LiveProgressPhasesAndThrottledCallback(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clk := newControllableClock(t0)

	store := newBatchFakePhotoStore()
	runStore := newFakeSyncRunStore()
	scanned := []domain.ScannedFile{
		{RelativePath: "2026/a.jpg", FileName: "a.jpg", FolderPath: "2026", BaseName: "a", Format: domain.FormatJPG, MediaType: domain.MediaTypePhoto, FileSize: 1000, ModTime: t0},
		{RelativePath: "2026/b.cr3", FileName: "b.cr3", FolderPath: "2026", BaseName: "b", Format: domain.FormatCR3, MediaType: domain.MediaTypePhoto, FileSize: 2000, ModTime: t0},
	}
	hashes := map[string]string{"2026/a.jpg": "h1", "2026/b.cr3": "h2"}

	var uc *usecase.SyncLibraryUseCase
	var scanSnap, hashSnap, procSnap domain.SyncReport

	scanner := &progressScannerFake{
		fakeMediaScanner: newFakeMediaScanner(scanned, hashes),
		walkProgressHook: func(_ context.Context, onFile func(string)) {
			onFile("2026/a.jpg")
			clk.Advance(1 * time.Second)
			onFile("2026/b.cr3")
			var err error
			scanSnap, err = uc.Status(t.Context())
			if err != nil {
				t.Fatalf("Status during scan failed: %v", err)
			}
		},
		hashProgressHook: func(_ context.Context, files []domain.ScannedFile, onBytes func(int64), onFileDone func(string)) {
			onBytes(1000)
			onFileDone(files[0].RelativePath)
			clk.Advance(2 * time.Second)
			onBytes(500)
			var err error
			hashSnap, err = uc.Status(t.Context())
			if err != nil {
				t.Fatalf("Status during hash failed: %v", err)
			}
			onBytes(1500)
			onFileDone(files[1].RelativePath)
		},
	}

	var procChecked atomic.Bool
	previews := &blockingPreviewFake{
		fakePreviewExtractor: newFakePreviewExtractor(),
		onEnsure: func(_ context.Context, _ string) error {
			if procChecked.CompareAndSwap(false, true) {
				clk.Advance(1 * time.Second)
				var err error
				procSnap, err = uc.Status(t.Context())
				if err != nil {
					t.Fatalf("Status during processing failed: %v", err)
				}
			}
			return nil
		},
	}

	var cbMu sync.Mutex
	var callbacks []domain.SyncReport
	uc = usecase.NewSyncLibraryUseCase(store, scanner, previews).
		WithSyncRunStore(runStore).
		WithClock(clk.Now).
		WithProgressClock(clk.Now).
		WithPrepareWorkers(1).
		WithProgressHandler(1*time.Second, func(rep domain.SyncReport) {
			cbMu.Lock()
			callbacks = append(callbacks, rep)
			cbMu.Unlock()
		})

	final, err := uc.Sync(t.Context())
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if final.Status != domain.SyncStatusCompleted || final.AddedCount != 2 {
		t.Fatalf("unexpected final report: %+v", final)
	}

	if scanSnap.Progress == nil || scanSnap.Progress.Phase != domain.SyncPhaseScanning ||
		scanSnap.Progress.FilesDiscovered != 2 || scanSnap.Progress.Percent != nil ||
		scanSnap.Progress.ETASec != nil || scanSnap.Progress.FilesPerSec <= 0 {
		t.Fatalf("unexpected scan snapshot: %+v", scanSnap.Progress)
	}
	if hashSnap.Progress == nil || hashSnap.Progress.Phase != domain.SyncPhaseHashing ||
		hashSnap.Progress.BytesRead != 1500 || hashSnap.Progress.BytesTotal != 3000 ||
		hashSnap.Progress.FilesProcessed != 1 || hashSnap.Progress.FilesTotal != 2 ||
		hashSnap.Progress.Percent == nil || *hashSnap.Progress.Percent != 50.0 ||
		hashSnap.Progress.BytesPerSec <= 0 || hashSnap.Progress.ETASec == nil {
		t.Fatalf("unexpected hash snapshot: %+v", hashSnap.Progress)
	}
	if procSnap.Progress == nil || procSnap.Progress.Phase != domain.SyncPhaseProcessing ||
		procSnap.Progress.FilesTotal != 2 || procSnap.Progress.BytesTotal != 3000 ||
		procSnap.Progress.BytesPerSec != 0 {
		t.Fatalf("unexpected processing snapshot: %+v", procSnap.Progress)
	}

	cbMu.Lock()
	cbCount := len(callbacks)
	cbMu.Unlock()
	if cbCount == 0 {
		t.Fatal("expected throttled progress callbacks to fire")
	}

	after, err := uc.Status(t.Context())
	if err != nil {
		t.Fatalf("Status after completion failed: %v", err)
	}
	if after.Status != domain.SyncStatusCompleted || after.Progress != nil {
		t.Fatalf("expected persisted completed status with nil live progress, got %+v", after)
	}
}

func TestSyncLibraryUseCase_CancelRunningAndIdleErrors(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	store := newBatchFakePhotoStore()
	// Seed an existing photo NOT in scanned; canceling must NOT mark it missing.
	store.seedPhoto(domain.Photo{
		ID:         "p-existing",
		StackKey:   "keep/photo/img",
		BaseName:   "img",
		FolderPath: "keep",
		MediaType:  domain.MediaTypePhoto,
		Status:     domain.FileStatusActive,
		Files: []domain.PhotoFile{{
			ID: "f-existing", PhotoID: "p-existing", ContentHash: "old",
			RelativePath: "keep/img.jpg", FileName: "img.jpg", FolderPath: "keep",
			Format: domain.FormatJPG, FileSize: 100, ModTime: t0, Status: domain.FileStatusActive,
		}},
	})

	runStore := newFakeSyncRunStore()
	scanned := []domain.ScannedFile{
		{RelativePath: "new/pic.jpg", FileName: "pic.jpg", FolderPath: "new", BaseName: "pic", Format: domain.FormatJPG, MediaType: domain.MediaTypePhoto, FileSize: 500, ModTime: t0},
	}
	hashes := map[string]string{"new/pic.jpg": "h-new"}

	hashStarted := make(chan struct{})
	scanner := &progressScannerFake{
		fakeMediaScanner: newFakeMediaScanner(scanned, hashes),
		hashProgressHook: func(ctx context.Context, _ []domain.ScannedFile, _ func(int64), _ func(string)) {
			close(hashStarted)
			<-ctx.Done()
		},
	}

	uc := usecase.NewSyncLibraryUseCase(store, scanner, newFakePreviewExtractor()).
		WithSyncRunStore(runStore)

	if err := uc.Cancel(); !errors.Is(err, domain.ErrSyncNotRunning) {
		t.Fatalf("Cancel when idle = %v, want ErrSyncNotRunning", err)
	}

	errCh := make(chan error, 1)
	repCh := make(chan domain.SyncReport, 1)
	go func() {
		rep, err := uc.Sync(t.Context())
		repCh <- rep
		errCh <- err
	}()

	<-hashStarted
	if err := uc.Cancel(); err != nil {
		t.Fatalf("Cancel active sync failed: %v", err)
	}

	err := <-errCh
	rep := <-repCh
	if !errors.Is(err, domain.ErrSyncCanceled) {
		t.Fatalf("Sync after Cancel = %v, want ErrSyncCanceled", err)
	}
	if rep.Status != domain.SyncStatusCanceled || rep.ErrorMessage != "" {
		t.Fatalf("unexpected canceled report: %+v", rep)
	}
	if store.markMissingCalled != 0 {
		t.Fatalf("expected MarkFilesMissing not to be called on cancel, got %d", store.markMissingCalled)
	}

	latest, err := uc.Status(t.Context())
	if err != nil || latest.Status != domain.SyncStatusCanceled {
		t.Fatalf("latest status after cancel = (%+v, %v)", latest, err)
	}

	// Subsequent sync should succeed once cancel state is cleared.
	scanner.hashProgressHook = nil
	nextRep, err := uc.Sync(t.Context())
	if err != nil || nextRep.Status != domain.SyncStatusCompleted {
		t.Fatalf("subsequent sync = (%+v, %v), want completed", nextRep, err)
	}
}
