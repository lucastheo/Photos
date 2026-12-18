package usecase

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucastheo/photos/internal/domain"
)

const (
	rateWindowDuration  = 5 * time.Second
	sampleMinInterval   = 250 * time.Millisecond
	minWindowSampleSpan = 0.25
	minPhaseElapsedSpan = 0.05
)

type progressMediaScanner interface {
	WalkWithProgress(ctx context.Context, onFile func(relativePath string)) ([]domain.ScannedFile, error)
	HashFilesWithProgress(
		ctx context.Context,
		files []domain.ScannedFile,
		onBytes func(int64),
		onFileDone func(string),
	) ([]domain.ScannedFile, error)
}

type rateSample struct {
	at    time.Time
	files int64
	bytes int64
}

type syncProgressTracker struct {
	filesDiscovered atomic.Int64
	filesProcessed  atomic.Int64
	bytesRead       atomic.Int64

	mu               sync.Mutex
	now              func() time.Time
	startedAt        time.Time
	phaseStartedAt   time.Time
	phase            domain.SyncPhase
	filesTotal       int
	bytesTotal       int64
	currentFile      string
	canceling        bool
	report           domain.SyncReport
	samples          []rateSample
	lastSampleAt     time.Time
	onProgress       func(domain.SyncReport)
	progressInterval time.Duration
	lastNotifyAt     time.Time
}

func newSyncProgressTracker(
	report domain.SyncReport,
	nowFn func() time.Time,
	onProgress func(domain.SyncReport),
	interval time.Duration,
) *syncProgressTracker {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	now := nowFn().UTC()
	return &syncProgressTracker{
		now:              nowFn,
		startedAt:        now,
		phaseStartedAt:   now,
		phase:            domain.SyncPhaseScanning,
		report:           report,
		onProgress:       onProgress,
		progressInterval: interval,
		lastNotifyAt:     now,
	}
}

func (t *syncProgressTracker) setPhase(phase domain.SyncPhase, filesTotal int, bytesTotal int64) {
	if t == nil {
		return
	}
	now := t.now().UTC()
	t.mu.Lock()
	t.phase = phase
	t.phaseStartedAt = now
	t.filesTotal = filesTotal
	if bytesTotal >= 0 {
		t.bytesTotal = bytesTotal
	}
	t.filesProcessed.Store(0)
	t.samples = []rateSample{{at: now, files: t.currentPhaseFilesLocked(), bytes: t.bytesRead.Load()}}
	t.lastSampleAt = now
	t.mu.Unlock()
}

func (t *syncProgressTracker) setFilesTotal(filesTotal int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.filesTotal = filesTotal
	t.mu.Unlock()
}

func (t *syncProgressTracker) recordDiscovered(relPath string) {
	if t == nil {
		return
	}
	count := t.filesDiscovered.Add(1)
	t.recordActivity(relPath, count, t.bytesRead.Load(), t.now().UTC())
}

func (t *syncProgressTracker) recordBytes(delta int64) {
	if t == nil || delta <= 0 {
		return
	}
	totalBytes := t.bytesRead.Add(delta)
	t.recordActivity("", t.filesProcessed.Load(), totalBytes, t.now().UTC())
}

func (t *syncProgressTracker) recordFileProcessed(relPath string) {
	if t == nil {
		return
	}
	count := t.filesProcessed.Add(1)
	t.recordActivity(relPath, count, t.bytesRead.Load(), t.now().UTC())
}

func (t *syncProgressTracker) recordActivity(relPath string, curFiles, bytesRead int64, now time.Time) {
	t.mu.Lock()
	if relPath != "" {
		t.currentFile = relPath
	}
	t.recordSampleLocked(now, curFiles, bytesRead)
	notify := t.shouldNotifyLocked(now)
	var snap domain.SyncReport
	if notify {
		t.lastNotifyAt = now
		snap = t.buildSnapshotLocked(now)
	}
	t.mu.Unlock()
	if notify {
		t.onProgress(snap)
	}
}

func (t *syncProgressTracker) updateReport(report domain.SyncReport) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.report.ScannedCount = report.ScannedCount
	t.report.AddedCount = report.AddedCount
	t.report.UpdatedCount = report.UpdatedCount
	t.report.MovedCount = report.MovedCount
	t.report.StackedCount = report.StackedCount
	t.report.DuplicateCount = report.DuplicateCount
	t.report.UnchangedCount = report.UnchangedCount
	t.report.MissingCount = report.MissingCount
	t.mu.Unlock()
}

func (t *syncProgressTracker) markCanceling() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.canceling = true
	t.mu.Unlock()
}

func (t *syncProgressTracker) snapshot() domain.SyncReport {
	now := t.now().UTC()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buildSnapshotLocked(now)
}

func (t *syncProgressTracker) buildSnapshotLocked(now time.Time) domain.SyncReport {
	discovered := int(t.filesDiscovered.Load())
	processed := int(t.filesProcessed.Load())
	bytesRead := t.bytesRead.Load()

	rep := t.report
	if t.phase == domain.SyncPhaseScanning {
		rep.ScannedCount = discovered
	}
	filesPerSec, bytesPerSec := t.computeRatesLocked(now, discovered, processed, bytesRead)
	pct, eta := t.computePercentAndETALocked(processed, bytesRead, filesPerSec, bytesPerSec)

	rep.Progress = &domain.SyncProgress{
		Phase:           t.phase,
		FilesDiscovered: discovered,
		FilesProcessed:  processed,
		FilesTotal:      t.filesTotal,
		BytesRead:       bytesRead,
		BytesTotal:      t.bytesTotal,
		FilesPerSec:     filesPerSec,
		BytesPerSec:     bytesPerSec,
		ElapsedSec:      max(0.0, now.Sub(t.startedAt).Seconds()),
		ETASec:          eta,
		Percent:         pct,
		CurrentFile:     t.currentFile,
		Canceling:       t.canceling,
	}
	return rep
}

func (t *syncProgressTracker) currentPhaseFilesLocked() int64 {
	if t.phase == domain.SyncPhaseScanning {
		return t.filesDiscovered.Load()
	}
	if t.phase == domain.SyncPhaseHashing || t.phase == domain.SyncPhaseProcessing {
		return t.filesProcessed.Load()
	}
	return 0
}

func (t *syncProgressTracker) recordSampleLocked(now time.Time, curFiles, bytesRead int64) {
	if !t.lastSampleAt.IsZero() && now.Sub(t.lastSampleAt) < sampleMinInterval {
		return
	}
	t.samples = append(t.samples, rateSample{at: now, files: curFiles, bytes: bytesRead})
	t.lastSampleAt = now
	for len(t.samples) > 1 && now.Sub(t.samples[1].at) > rateWindowDuration {
		t.samples = t.samples[1:]
	}
}

func (t *syncProgressTracker) shouldNotifyLocked(now time.Time) bool {
	if t.onProgress == nil || t.progressInterval <= 0 {
		return false
	}
	return now.Sub(t.lastNotifyAt) >= t.progressInterval
}

func (t *syncProgressTracker) computeRatesLocked(
	now time.Time,
	discovered, processed int,
	bytesRead int64,
) (float64, float64) {
	var curFiles int64
	switch t.phase {
	case domain.SyncPhaseScanning:
		curFiles = int64(discovered)
	case domain.SyncPhaseHashing, domain.SyncPhaseProcessing:
		curFiles = int64(processed)
	default:
		return 0, 0
	}

	if len(t.samples) > 0 {
		oldest := t.samples[0]
		if dt := now.Sub(oldest.at).Seconds(); dt >= minWindowSampleSpan {
			fps := max(0.0, float64(curFiles-oldest.files)/dt)
			var bps float64
			if t.phase == domain.SyncPhaseHashing {
				bps = max(0.0, float64(bytesRead-oldest.bytes)/dt)
			}
			return fps, bps
		}
	}

	dt := now.Sub(t.phaseStartedAt).Seconds()
	if dt < minPhaseElapsedSpan {
		return 0, 0
	}
	fps := max(0.0, float64(curFiles)/dt)
	var bps float64
	if t.phase == domain.SyncPhaseHashing {
		bps = max(0.0, float64(bytesRead)/dt)
	}
	return fps, bps
}

func (t *syncProgressTracker) computePercentAndETALocked(
	processed int,
	bytesRead int64,
	filesPerSec, bytesPerSec float64,
) (*float64, *float64) {
	switch t.phase {
	case domain.SyncPhaseHashing:
		if t.bytesTotal > 0 {
			return calcRatioProgress(float64(bytesRead), float64(t.bytesTotal), bytesPerSec)
		}
		if t.filesTotal > 0 {
			return calcRatioProgress(float64(processed), float64(t.filesTotal), filesPerSec)
		}
		return nil, nil
	case domain.SyncPhaseProcessing:
		if t.filesTotal > 0 {
			return calcRatioProgress(float64(processed), float64(t.filesTotal), filesPerSec)
		}
		return nil, nil
	case domain.SyncPhaseFinalizing:
		pct, eta := 100.0, 0.0
		return &pct, &eta
	default:
		return nil, nil
	}
}

func calcRatioProgress(done, total, rate float64) (*float64, *float64) {
	if total <= 0 {
		return nil, nil
	}
	pct := min(100.0, max(0.0, (done/total)*100.0))
	if rate <= 0 {
		return &pct, nil
	}
	eta := max(0.0, (total-done)/rate)
	return &pct, &eta
}
