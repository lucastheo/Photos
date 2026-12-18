package usecase

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/lucastheo/photos/internal/domain"
)

const syncBatchSize = 128

type photoBatchCreator interface {
	CreatePhotosBatch(ctx context.Context, photos []domain.Photo) error
}

type preparedScannedFile struct {
	sf      domain.ScannedFile
	meta    domain.MediaMetadata
	hasMeta bool
}

type cacheDedupEntry struct {
	done chan struct{}
	err  error
}

type cacheDedupGate struct {
	mu      sync.Mutex
	entries map[string]*cacheDedupEntry
}

func newCacheDedupGate() *cacheDedupGate {
	return &cacheDedupGate{
		entries: make(map[string]*cacheDedupEntry),
	}
}

func (u *SyncLibraryUseCase) reconcileRemainingChunks(
	ctx context.Context,
	remaining []domain.ScannedFile,
	now time.Time,
	report *domain.SyncReport,
	tracker *syncProgressTracker,
) error {
	for i := 0; i < len(remaining); i += syncBatchSize {
		chunk := remaining[i:min(i+syncBatchSize, len(remaining))]
		prepared, err := u.prepareChunkMedia(ctx, chunk, tracker)
		if err != nil {
			return err
		}
		if err := u.persistPreparedChunk(ctx, prepared, now, report); err != nil {
			return err
		}
		tracker.updateReport(*report)
		if err := u.reportChunkProgress(ctx, report); err != nil {
			return err
		}
	}
	return nil
}

func (u *SyncLibraryUseCase) reportChunkProgress(ctx context.Context, report *domain.SyncReport) error {
	if u.runs == nil {
		return nil
	}
	if err := u.runs.UpdateSyncRun(ctx, *report); err != nil {
		return fmt.Errorf("update sync progress: %w", err)
	}
	return nil
}

func (u *SyncLibraryUseCase) prepareChunkMedia(
	ctx context.Context,
	chunk []domain.ScannedFile,
	tracker *syncProgressTracker,
) ([]preparedScannedFile, error) {
	prepared := make([]preparedScannedFile, len(chunk))
	gate := newCacheDedupGate()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(u.effectivePrepareWorkers())

	for i, sf := range chunk {
		g.Go(func() error {
			item, err := u.prepareSingleFile(gctx, sf, gate)
			if err != nil {
				return err
			}
			prepared[i] = item
			tracker.recordFileProcessed(sf.RelativePath)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return prepared, nil
}

func (u *SyncLibraryUseCase) prepareSingleFile(
	ctx context.Context,
	sf domain.ScannedFile,
	gate *cacheDedupGate,
) (preparedScannedFile, error) {
	meta, hasMeta, err := u.extractMetadataBestEffort(ctx, sf)
	if err != nil {
		return preparedScannedFile{}, err
	}
	if err := u.ensurePreviewCacheDedup(ctx, sf, meta.EXIF.Orientation, gate); err != nil {
		return preparedScannedFile{}, err
	}
	return preparedScannedFile{sf: sf, meta: meta, hasMeta: hasMeta}, nil
}

func (u *SyncLibraryUseCase) extractMetadataBestEffort(
	ctx context.Context,
	sf domain.ScannedFile,
) (domain.MediaMetadata, bool, error) {
	meta, hasMeta, err := u.extractMetadata(ctx, sf)
	if err == nil {
		return meta, hasMeta, nil
	}
	if isContextError(err) || u.onMediaError == nil {
		return domain.MediaMetadata{}, false, err
	}
	u.onMediaError(sf.RelativePath, err)
	return domain.MediaMetadata{}, false, nil
}

func (u *SyncLibraryUseCase) ensurePreviewCacheBestEffort(
	ctx context.Context,
	sf domain.ScannedFile,
	orientation int,
) error {
	err := u.ensurePreviewCache(ctx, sf, orientation)
	if err == nil {
		return nil
	}
	if isContextError(err) || u.onMediaError == nil {
		return err
	}
	u.onMediaError(sf.RelativePath, err)
	return nil
}

func (u *SyncLibraryUseCase) ensurePreviewCacheDedup(
	ctx context.Context,
	sf domain.ScannedFile,
	orientation int,
	gate *cacheDedupGate,
) error {
	if u.previews == nil {
		return nil
	}
	if sf.ContentHash == "" || gate == nil {
		return u.ensurePreviewCacheBestEffort(ctx, sf, orientation)
	}
	entry, owner := gate.acquire(sf.ContentHash)
	if !owner {
		return waitCacheGateEntry(ctx, entry)
	}
	entry.err = u.ensurePreviewCacheBestEffort(ctx, sf, orientation)
	close(entry.done)
	return entry.err
}

func (g *cacheDedupGate) acquire(hash string) (*cacheDedupEntry, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if existing, ok := g.entries[hash]; ok {
		return existing, false
	}
	created := &cacheDedupEntry{done: make(chan struct{})}
	g.entries[hash] = created
	return created, true
}

func waitCacheGateEntry(ctx context.Context, entry *cacheDedupEntry) error {
	select {
	case <-entry.done:
		return entry.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

type chunkPersistState struct {
	pendingNew     []domain.Photo
	pendingByHash  map[string]int
	pendingByStack map[string]int
}

func newChunkPersistState(capacity int) *chunkPersistState {
	return &chunkPersistState{
		pendingNew:     make([]domain.Photo, 0, capacity),
		pendingByHash:  make(map[string]int, capacity),
		pendingByStack: make(map[string]int, capacity),
	}
}

func (u *SyncLibraryUseCase) persistPreparedChunk(
	ctx context.Context,
	prepared []preparedScannedFile,
	now time.Time,
	report *domain.SyncReport,
) error {
	state := newChunkPersistState(len(prepared))
	for _, item := range prepared {
		if err := u.reconcilePreparedItem(ctx, item, state, now, report); err != nil {
			return err
		}
	}
	return u.flushPendingNewPhotos(ctx, state.pendingNew, report)
}

func (u *SyncLibraryUseCase) reconcilePreparedItem(
	ctx context.Context,
	item preparedScannedFile,
	state *chunkPersistState,
	now time.Time,
	report *domain.SyncReport,
) error {
	if idx, ok := state.pendingByHash[item.sf.ContentHash]; ok {
		attachPendingDuplicate(&state.pendingNew[idx], u.newID(), item.sf, now, report)
		return nil
	}
	handled, err := u.tryAttachPersistedDuplicate(ctx, item.sf, now, report)
	if err != nil || handled {
		return err
	}
	if item.sf.MediaType == domain.MediaTypePhoto {
		handled, err = u.tryAttachChunkOrPersistedStack(ctx, item, state, now, report)
		if err != nil || handled {
			return err
		}
	}
	addPendingNewPhoto(u.newID(), u.newID(), item, state, now)
	return nil
}

func attachPendingDuplicate(
	parent *domain.Photo,
	fileID string,
	sf domain.ScannedFile,
	now time.Time,
	report *domain.SyncReport,
) {
	parent.Files = append(parent.Files, buildNewPhotoFile(fileID, parent.ID, sf, now))
	parent.Formats = domain.UniqueSortedFormats(parent.Files)
	report.DuplicateCount++
}

func (u *SyncLibraryUseCase) tryAttachPersistedDuplicate(
	ctx context.Context,
	sf domain.ScannedFile,
	now time.Time,
	report *domain.SyncReport,
) (bool, error) {
	matches, err := u.photos.FindFilesByContentHash(ctx, sf.ContentHash)
	if err != nil {
		return false, fmt.Errorf("find files by hash %q: %w", sf.ContentHash, err)
	}
	for _, m := range matches {
		if m.Status != domain.FileStatusActive {
			continue
		}
		file := buildNewPhotoFile(u.newID(), m.PhotoID, sf, now)
		if err := u.photos.AttachFile(ctx, m.PhotoID, file); err != nil {
			return false, fmt.Errorf("attach duplicate file %q: %w", sf.RelativePath, err)
		}
		report.DuplicateCount++
		return true, nil
	}
	return false, nil
}

func (u *SyncLibraryUseCase) tryAttachChunkOrPersistedStack(
	ctx context.Context,
	item preparedScannedFile,
	state *chunkPersistState,
	now time.Time,
	report *domain.SyncReport,
) (bool, error) {
	stackKey := domain.ComputeStackKey(item.sf.FolderPath, item.sf.MediaType, item.sf.BaseName, item.sf.Format)
	if idx, ok := state.pendingByStack[stackKey]; ok {
		attachPendingStackFile(u.newID(), &state.pendingNew[idx], item, now, report)
		state.pendingByHash[item.sf.ContentHash] = idx
		return true, nil
	}
	existing, err := u.photos.GetByStackKey(ctx, stackKey)
	if err != nil && !errors.Is(err, domain.ErrPhotoNotFound) {
		return false, fmt.Errorf("lookup stack key %q: %w", stackKey, err)
	}
	if err != nil || existing.Status != domain.FileStatusActive {
		return false, nil
	}
	file := buildNewPhotoFile(u.newID(), existing.ID, item.sf, now)
	if err := u.photos.AttachFile(ctx, existing.ID, file); err != nil {
		return false, fmt.Errorf("attach stacked file %q: %w", item.sf.RelativePath, err)
	}
	if item.hasMeta && hasStrictlyHigherPriority(item.sf.Format, existing.Files) {
		if err := u.updateParentPhotoMetadata(ctx, existing, item.meta, item.sf.ModTime, now); err != nil {
			return false, err
		}
	}
	report.StackedCount++
	return true, nil
}

func attachPendingStackFile(
	fileID string,
	parent *domain.Photo,
	item preparedScannedFile,
	now time.Time,
	report *domain.SyncReport,
) {
	upgrade := item.hasMeta && hasStrictlyHigherPriority(item.sf.Format, parent.Files)
	parent.Files = append(parent.Files, buildNewPhotoFile(fileID, parent.ID, item.sf, now))
	parent.Formats = domain.UniqueSortedFormats(parent.Files)
	if upgrade {
		applyMetaToPhoto(parent, item.meta, item.sf.ModTime, now)
	}
	report.StackedCount++
}

func addPendingNewPhoto(
	photoID, fileID string,
	item preparedScannedFile,
	state *chunkPersistState,
	now time.Time,
) {
	photo := buildPreparedPhoto(photoID, fileID, item, now)
	idx := len(state.pendingNew)
	state.pendingNew = append(state.pendingNew, photo)
	state.pendingByHash[item.sf.ContentHash] = idx
	if item.sf.MediaType == domain.MediaTypePhoto {
		state.pendingByStack[photo.StackKey] = idx
	}
}

func buildPreparedPhoto(photoID, fileID string, item preparedScannedFile, now time.Time) domain.Photo {
	sf := item.sf
	takenAt := item.meta.TakenAt
	if takenAt == nil {
		t := sf.ModTime
		takenAt = &t
	}
	return domain.Photo{
		ID:          photoID,
		StackKey:    domain.ComputeStackKey(sf.FolderPath, sf.MediaType, sf.BaseName, sf.Format),
		BaseName:    sf.BaseName,
		FolderPath:  sf.FolderPath,
		MediaType:   sf.MediaType,
		Formats:     []domain.MediaFormat{sf.Format},
		Files:       []domain.PhotoFile{buildNewPhotoFile(fileID, photoID, sf, now)},
		Width:       item.meta.Width,
		Height:      item.meta.Height,
		DurationSec: item.meta.DurationSec,
		TakenAt:     takenAt,
		EXIF:        item.meta.EXIF,
		ViewCount:   0,
		Status:      domain.FileStatusActive,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

func applyMetaToPhoto(dst *domain.Photo, meta domain.MediaMetadata, fallbackModTime, now time.Time) {
	if meta.Width > 0 && meta.Height > 0 {
		dst.Width = meta.Width
		dst.Height = meta.Height
	}
	if meta.DurationSec > 0 {
		dst.DurationSec = meta.DurationSec
	}
	if meta.TakenAt != nil {
		dst.TakenAt = meta.TakenAt
	} else if dst.TakenAt == nil {
		t := fallbackModTime
		dst.TakenAt = &t
	}
	dst.EXIF = meta.EXIF
	dst.UpdatedAt = now
}

func (u *SyncLibraryUseCase) flushPendingNewPhotos(
	ctx context.Context,
	pending []domain.Photo,
	report *domain.SyncReport,
) error {
	if len(pending) == 0 {
		return nil
	}
	if batchStore, ok := u.photos.(photoBatchCreator); ok {
		if err := batchStore.CreatePhotosBatch(ctx, pending); err != nil {
			return fmt.Errorf("create photos batch: %w", err)
		}
		report.AddedCount += len(pending)
		return nil
	}
	for _, photo := range pending {
		if err := u.photos.CreatePhoto(ctx, photo); err != nil {
			return fmt.Errorf("create photo %q: %w", photo.BaseName, err)
		}
		report.AddedCount++
	}
	return nil
}
