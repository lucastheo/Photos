package usecase

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucastheo/photos/internal/domain"
)

const staleRunReason = "interrupted by server restart"

// SyncPhotoStore defines the persistence operations required by
// SyncLibraryUseCase to reconcile library files with logical photos.
type SyncPhotoStore interface {
	ListAllFiles(ctx context.Context) ([]domain.PhotoFile, error)
	GetByID(ctx context.Context, photoID string) (domain.Photo, error)
	GetByStackKey(ctx context.Context, stackKey string) (domain.Photo, error)
	FindFilesByContentHash(ctx context.Context, contentHash string) ([]domain.PhotoFile, error)
	CreatePhoto(ctx context.Context, photo domain.Photo) error
	AttachFile(ctx context.Context, photoID string, file domain.PhotoFile) error
	UpdateFileInPlace(ctx context.Context, file domain.PhotoFile) error
	UpdatePhotoMetadata(ctx context.Context, photo domain.Photo) error
	MoveFilesBatch(ctx context.Context, moves []domain.FileMove, now time.Time) error
	SplitMovedFile(ctx context.Context, fileID string, newPhoto domain.Photo, move domain.FileMove, now time.Time) error
	MarkFilesMissing(ctx context.Context, fileIDs []string, now time.Time) error
	PurgeMissing(ctx context.Context) (int64, error)
}

// SyncRunStore tracks the lifecycle and counters of library synchronization runs.
type SyncRunStore interface {
	CreateSyncRun(ctx context.Context, report domain.SyncReport) error
	UpdateSyncRun(ctx context.Context, report domain.SyncReport) error
	GetLatestSyncRun(ctx context.Context) (domain.SyncReport, error)
	ListSyncRuns(ctx context.Context, limit int) ([]domain.SyncReport, error)
	RecoverStaleRuns(ctx context.Context, reason string, now time.Time) (int64, error)
}

// DatabaseMaintainer handles database backup and WAL checkpoint operations
// surrounding destructive purge and sync completion boundaries.
type DatabaseMaintainer interface {
	Backup(ctx context.Context, suffix string) (string, error)
	Checkpoint(ctx context.Context) error
}

// MediaScanner discovers media files on disk and hashes changed or new files.
type MediaScanner interface {
	Walk(ctx context.Context) ([]domain.ScannedFile, error)
	HashFiles(ctx context.Context, files []domain.ScannedFile) ([]domain.ScannedFile, error)
}

// MetadataExtractor parses dimensions, capture timestamps, duration, and EXIF
// metadata from a media file inside the library.
type MetadataExtractor interface {
	Extract(ctx context.Context, relativePath string, format domain.MediaFormat) (domain.MediaMetadata, error)
}

// PreviewExtractor ensures cached grid thumbnails and web previews exist for a
// scanned or updated media file.
type PreviewExtractor interface {
	EnsureCache(ctx context.Context, relativePath, contentHash string, format domain.MediaFormat, orientation int) error
}

// SyncLibraryUseCase orchestrates incremental 4-step library synchronization,
// missing-record purging, sync status retrieval, and stale run recovery.
type SyncLibraryUseCase struct {
	photos           SyncPhotoStore
	scanner          MediaScanner
	previews         PreviewExtractor
	extractor        MetadataExtractor
	runs             SyncRunStore
	maintainer       DatabaseMaintainer
	roots            []domain.LibraryRoot
	prepareWorkers   int
	onMediaError     func(relativePath string, err error)
	onProgress       func(domain.SyncReport)
	progressInterval time.Duration
	now              func() time.Time
	progressNow      func() time.Time
	newID            func() string
	running          atomic.Bool
	cancelRequested  atomic.Bool
	mu               sync.Mutex
	activeCancel     context.CancelFunc
	activeTracker    *syncProgressTracker
}

// NewSyncLibraryUseCase constructs a concrete SyncLibraryUseCase configured with
// required photo persistence, media scanner, and preview cache extractor ports.
func NewSyncLibraryUseCase(
	photos SyncPhotoStore,
	scanner MediaScanner,
	previews PreviewExtractor,
) *SyncLibraryUseCase {
	return &SyncLibraryUseCase{
		photos:   photos,
		scanner:  scanner,
		previews: previews,
		now:      func() time.Time { return time.Now().UTC() },
		newID:    newUUIDv4,
	}
}

// WithMetadataExtractor configures an optional MetadataExtractor for EXIF and
// media dimension extraction during sync.
func (u *SyncLibraryUseCase) WithMetadataExtractor(extractor MetadataExtractor) *SyncLibraryUseCase {
	u.extractor = extractor
	return u
}

// WithSyncRunStore configures an optional SyncRunStore for persisting sync
// progress and history.
func (u *SyncLibraryUseCase) WithSyncRunStore(runs SyncRunStore) *SyncLibraryUseCase {
	u.runs = runs
	return u
}

// WithDatabaseMaintainer configures an optional DatabaseMaintainer for
// post-sync WAL checkpoints and pre-purge database backups.
func (u *SyncLibraryUseCase) WithDatabaseMaintainer(maintainer DatabaseMaintainer) *SyncLibraryUseCase {
	u.maintainer = maintainer
	return u
}

// WithLibraryRoots configures the library roots used for per-root unmounted-drive
// availability guards during sync preflight.
func (u *SyncLibraryUseCase) WithLibraryRoots(roots []domain.LibraryRoot) *SyncLibraryUseCase {
	u.roots = slices.Clone(roots)
	return u
}

// WithClock overrides the clock function used for sync timestamps.
func (u *SyncLibraryUseCase) WithClock(nowFunc func() time.Time) *SyncLibraryUseCase {
	if nowFunc != nil {
		u.now = nowFunc
	}
	return u
}

// WithProgressClock overrides the concurrency-safe clock function used for
// live progress elapsed and throughput calculations.
func (u *SyncLibraryUseCase) WithProgressClock(nowFunc func() time.Time) *SyncLibraryUseCase {
	if nowFunc != nil {
		u.progressNow = nowFunc
	}
	return u
}

// WithIDGenerator overrides the ID generator used for new photos, files, and
// sync runs.
func (u *SyncLibraryUseCase) WithIDGenerator(idFunc func() string) *SyncLibraryUseCase {
	if idFunc != nil {
		u.newID = idFunc
	}
	return u
}

// WithPrepareWorkers configures concurrency for parallel metadata extraction
// and preview cache generation across sync batches.
func (u *SyncLibraryUseCase) WithPrepareWorkers(workers int) *SyncLibraryUseCase {
	if workers > 0 {
		u.prepareWorkers = workers
	}
	return u
}

// WithMediaErrorHandler configures an optional callback invoked when non-fatal
// media metadata or preview decoding fails for a single file during sync.
// When unset, media decode errors abort the sync run.
func (u *SyncLibraryUseCase) WithMediaErrorHandler(handler func(relativePath string, err error)) *SyncLibraryUseCase {
	u.onMediaError = handler
	return u
}

// WithProgressHandler configures an optional throttled callback invoked during
// an active sync run whenever progress activity crosses interval.
func (u *SyncLibraryUseCase) WithProgressHandler(interval time.Duration, handler func(domain.SyncReport)) *SyncLibraryUseCase {
	u.progressInterval = interval
	u.onProgress = handler
	return u
}

func (u *SyncLibraryUseCase) effectivePrepareWorkers() int {
	if u.prepareWorkers > 0 {
		return u.prepareWorkers
	}
	return min(4, max(1, runtime.NumCPU()/2))
}

// Sync executes an incremental 4-step library scan and reconciliation pass,
// guarding against concurrent sync executions.
func (u *SyncLibraryUseCase) Sync(ctx context.Context) (domain.SyncReport, error) {
	if u.photos == nil || u.scanner == nil {
		return domain.SyncReport{}, errors.New("sync use case requires photo store and media scanner")
	}
	if !u.running.CompareAndSwap(false, true) {
		return domain.SyncReport{}, domain.ErrSyncInProgress
	}
	defer u.running.Store(false)

	report := domain.SyncReport{
		ID:        u.newID(),
		StartedAt: u.now().UTC(),
		Status:    domain.SyncStatusRunning,
	}
	if u.runs != nil {
		if err := u.runs.CreateSyncRun(ctx, report); err != nil {
			return report, fmt.Errorf("create sync run: %w", err)
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	tracker := newSyncProgressTracker(report, u.progressNow, u.onProgress, u.progressInterval)
	u.registerActiveRun(cancel, tracker)
	defer u.clearActiveRun()

	if err := u.runSyncPipeline(runCtx, &report, tracker); err != nil {
		if u.cancelRequested.Load() && errors.Is(err, context.Canceled) {
			return report, u.cancelSyncRun(ctx, &report)
		}
		return report, u.failSyncRun(ctx, &report, err)
	}
	return u.finishSyncRun(ctx, report)
}

func (u *SyncLibraryUseCase) registerActiveRun(cancel context.CancelFunc, tracker *syncProgressTracker) {
	u.mu.Lock()
	u.cancelRequested.Store(false)
	u.activeCancel = cancel
	u.activeTracker = tracker
	u.mu.Unlock()
}

func (u *SyncLibraryUseCase) clearActiveRun() {
	u.mu.Lock()
	u.activeCancel = nil
	u.activeTracker = nil
	u.cancelRequested.Store(false)
	u.mu.Unlock()
}

// Cancel requests cancellation of the currently running library synchronization.
// It returns domain.ErrSyncNotRunning if no sync is active.
func (u *SyncLibraryUseCase) Cancel() error {
	u.mu.Lock()
	cancel := u.activeCancel
	tracker := u.activeTracker
	if cancel == nil {
		u.mu.Unlock()
		return domain.ErrSyncNotRunning
	}
	u.cancelRequested.Store(true)
	tracker.markCanceling()
	u.mu.Unlock()
	cancel()
	return nil
}

func (u *SyncLibraryUseCase) runSyncPipeline(
	ctx context.Context,
	report *domain.SyncReport,
	tracker *syncProgressTracker,
) error {
	tracker.setPhase(domain.SyncPhaseScanning, 0, 0)
	scanned, existing, err := u.preflight(ctx, tracker)
	if err != nil {
		return err
	}
	report.ScannedCount = len(scanned)
	tracker.setPhase(domain.SyncPhaseDiffing, len(scanned), 0)

	diffNow := u.now().UTC()
	diff, err := u.computeFastDiff(ctx, scanned, existing, diffNow, report)
	if err != nil {
		return err
	}
	tracker.updateReport(*report)

	hashed, err := u.hashPendingFiles(ctx, diff.toHash, tracker)
	if err != nil {
		return err
	}

	reconcileNow := u.now().UTC()
	if err := u.reconcileHashed(ctx, hashed, diff, reconcileNow, report, tracker); err != nil {
		return err
	}
	tracker.setPhase(domain.SyncPhaseFinalizing, 0, -1)
	err = u.markRemainingMissing(ctx, diff.unseen, diff.consumedIDs, reconcileNow, report)
	tracker.updateReport(*report)
	return err
}

func (u *SyncLibraryUseCase) hashPendingFiles(
	ctx context.Context,
	toHash []domain.ScannedFile,
	tracker *syncProgressTracker,
) ([]domain.ScannedFile, error) {
	if len(toHash) == 0 {
		return nil, nil
	}
	var totalBytes int64
	for _, sf := range toHash {
		totalBytes += sf.FileSize
	}
	tracker.setPhase(domain.SyncPhaseHashing, len(toHash), totalBytes)

	var hashed []domain.ScannedFile
	var err error
	if ps, ok := u.scanner.(progressMediaScanner); ok {
		hashed, err = ps.HashFilesWithProgress(
			ctx,
			toHash,
			func(n int64) { tracker.recordBytes(n) },
			func(rel string) { tracker.recordFileProcessed(rel) },
		)
	} else {
		hashed, err = u.scanner.HashFiles(ctx, toHash)
	}
	if err != nil {
		return nil, fmt.Errorf("hash media files: %w", err)
	}
	return hashed, nil
}

func (u *SyncLibraryUseCase) preflight(
	ctx context.Context,
	tracker *syncProgressTracker,
) ([]domain.ScannedFile, []domain.PhotoFile, error) {
	var rawScanned []domain.ScannedFile
	var err error
	if ps, ok := u.scanner.(progressMediaScanner); ok {
		rawScanned, err = ps.WalkWithProgress(ctx, func(rel string) {
			tracker.recordDiscovered(rel)
		})
	} else {
		rawScanned, err = u.scanner.Walk(ctx)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", domain.ErrLibraryUnavailable, err)
	}
	existing, err := u.photos.ListAllFiles(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list existing files: %w", err)
	}
	scanned := normalizeScannedFiles(rawScanned)
	if len(scanned) == 0 && hasActiveFile(existing) {
		return nil, nil, fmt.Errorf(
			"%w: scanner discovered 0 files while active records exist",
			domain.ErrLibraryUnavailable,
		)
	}
	if err := checkPerRootAvailability(u.roots, scanned, existing); err != nil {
		return nil, nil, err
	}
	return scanned, existing, nil
}

func checkPerRootAvailability(
	roots []domain.LibraryRoot,
	scanned []domain.ScannedFile,
	existing []domain.PhotoFile,
) error {
	if len(roots) == 0 {
		return nil
	}
	scannedByRoot := make(map[string]int, len(roots))
	for _, sf := range scanned {
		if name := domain.RootNameForPath(roots, sf.RelativePath); name != "" {
			scannedByRoot[name]++
		}
	}
	activeByRoot := make(map[string]int, len(roots))
	for _, f := range existing {
		if f.Status != domain.FileStatusActive {
			continue
		}
		if name := domain.RootNameForPath(roots, f.RelativePath); name != "" {
			activeByRoot[name]++
		}
	}
	for _, r := range roots {
		if r.Name != "" && scannedByRoot[r.Name] == 0 && activeByRoot[r.Name] > 0 {
			return fmt.Errorf(
				"%w: library root %q discovered 0 files while active records exist",
				domain.ErrLibraryUnavailable,
				r.Name,
			)
		}
	}
	return nil
}

func (u *SyncLibraryUseCase) cancelSyncRun(ctx context.Context, report *domain.SyncReport) error {
	finishedAt := u.now().UTC()
	report.FinishedAt = &finishedAt
	report.Status = domain.SyncStatusCanceled
	report.ErrorMessage = ""
	if u.runs == nil {
		return domain.ErrSyncCanceled
	}
	if err := u.runs.UpdateSyncRun(context.WithoutCancel(ctx), *report); err != nil {
		return errors.Join(domain.ErrSyncCanceled, fmt.Errorf("update canceled sync run: %w", err))
	}
	return domain.ErrSyncCanceled
}

func (u *SyncLibraryUseCase) failSyncRun(ctx context.Context, report *domain.SyncReport, cause error) error {
	finishedAt := u.now().UTC()
	report.FinishedAt = &finishedAt
	report.Status = domain.SyncStatusFailed
	report.ErrorMessage = cause.Error()
	if u.runs == nil {
		return cause
	}
	if err := u.runs.UpdateSyncRun(context.WithoutCancel(ctx), *report); err != nil {
		return errors.Join(cause, fmt.Errorf("update failed sync run: %w", err))
	}
	return cause
}

func (u *SyncLibraryUseCase) finishSyncRun(ctx context.Context, report domain.SyncReport) (domain.SyncReport, error) {
	finishedAt := u.now().UTC()
	report.FinishedAt = &finishedAt
	report.Status = domain.SyncStatusCompleted
	if u.runs != nil {
		if err := u.runs.UpdateSyncRun(ctx, report); err != nil {
			return report, fmt.Errorf("update sync run: %w", err)
		}
	}
	if u.maintainer != nil {
		if err := u.maintainer.Checkpoint(ctx); err != nil {
			return report, fmt.Errorf("checkpoint database: %w", err)
		}
	}
	return report, nil
}

// PurgeMissing creates a pre-purge database backup when a DatabaseMaintainer
// is configured and then deletes all missing files and orphaned missing photos.
func (u *SyncLibraryUseCase) PurgeMissing(ctx context.Context) (int64, error) {
	if u.photos == nil {
		return 0, errors.New("sync use case requires photo store")
	}
	if u.maintainer != nil {
		suffix := fmt.Sprintf("pre_purge_%d", u.now().UTC().Unix())
		if _, err := u.maintainer.Backup(ctx, suffix); err != nil {
			return 0, fmt.Errorf("backup before purge: %w", err)
		}
	}
	purged, err := u.photos.PurgeMissing(ctx)
	if err != nil {
		return 0, fmt.Errorf("purge missing records: %w", err)
	}
	return purged, nil
}

// Status returns live progress for an active synchronization run, or the latest
// persisted synchronization report, or domain.ErrSyncNotFound if none exists.
func (u *SyncLibraryUseCase) Status(ctx context.Context) (domain.SyncReport, error) {
	u.mu.Lock()
	tracker := u.activeTracker
	u.mu.Unlock()
	if tracker != nil {
		return tracker.snapshot(), nil
	}
	if u.runs == nil {
		return domain.SyncReport{}, domain.ErrSyncNotFound
	}
	report, err := u.runs.GetLatestSyncRun(ctx)
	if err != nil {
		return domain.SyncReport{}, fmt.Errorf("get latest sync run: %w", err)
	}
	return report, nil
}

// RecoverStaleRuns marks any leftover running sync records as failed after an
// unexpected shutdown or crash.
func (u *SyncLibraryUseCase) RecoverStaleRuns(ctx context.Context) (int64, error) {
	if u.runs == nil {
		return 0, nil
	}
	recovered, err := u.runs.RecoverStaleRuns(ctx, staleRunReason, u.now().UTC())
	if err != nil {
		return 0, fmt.Errorf("recover stale sync runs: %w", err)
	}
	return recovered, nil
}
