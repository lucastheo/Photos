package media_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lucastheo/photos/internal/adapter/media"
	"github.com/lucastheo/photos/internal/domain"
)

func BenchmarkHasher_HashFiles(b *testing.B) {
	libDir := b.TempDir()
	payload := bytes.Repeat([]byte("phototracker-hash-bench-"), 1024*11) // ~264 KB per file
	const fileCount = 32
	files := make([]domain.ScannedFile, 0, fileCount)
	for i := range fileCount {
		rel := fmt.Sprintf("batch/file_%02d.jpg", i)
		writeBenchFile(b, libDir, rel, payload)
		files = append(files, domain.ScannedFile{
			RelativePath: rel,
			Format:       domain.FormatJPG,
			FileSize:     int64(len(payload)),
		})
	}

	workerCounts := []int{1, 4, max(1, runtime.NumCPU())}
	ctx := context.Background()
	for _, workers := range workerCounts {
		b.Run(fmt.Sprintf("workers_%d", workers), func(b *testing.B) {
			hasher := media.NewHasher(libDir, workers)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload) * fileCount))
			b.ResetTimer()
			for b.Loop() {
				out, err := hasher.HashFiles(ctx, files)
				if err != nil || len(out) != fileCount {
					b.Fatalf("HashFiles failed: len=%d err=%v", len(out), err)
				}
			}
		})
	}
}

func BenchmarkEXIFExtractor_NativeJPEG(b *testing.B) {
	libDir := b.TempDir()
	tiff := buildTIFFFixture(tiffFixtureSpec{
		littleEndian: true,
		orientation:  6,
		makeName:     "Canon",
		modelName:    "EOS R5",
		lensModel:    "RF 24-70mm F2.8L",
		iso:          200,
		fnumNum:      28,
		fnumDen:      10,
		expNum:       1,
		expDen:       250,
		focalNum:     35,
		focalDen:     1,
		width:        1200,
		height:       800,
		dateTimeOrig: "2026:05:14 10:30:45",
		includeGPS:   true,
		latRef:       "S",
		latDMS:       [3][2]uint32{{23, 1}, {33, 1}, {180, 100}},
		lngRef:       "W",
		lngDMS:       [3][2]uint32{{46, 1}, {38, 1}, {0, 1}},
	})
	jpgBytes := injectJPEGAPP1(encodeBenchJPEG(b, 1200, 800), tiff)
	writeBenchFile(b, libDir, "exif.jpg", jpgBytes)

	ext := media.NewEXIFExtractor(libDir)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		meta, err := ext.Extract(ctx, "exif.jpg", domain.FormatJPG)
		if err != nil || meta.Width != 800 || meta.Height != 1200 {
			b.Fatalf("Extract failed: %+v err=%v", meta, err)
		}
	}
}

func BenchmarkPreviewExtractor_ThumbnailAndCacheHit(b *testing.B) {
	libDir := b.TempDir()
	cacheDir := b.TempDir()
	writeBenchFile(b, libDir, "sample.jpg", encodeBenchJPEG(b, 1600, 1200))

	ext := media.NewPreviewExtractor(libDir, cacheDir, min(4, max(1, runtime.NumCPU()/2))).WithTools("", "", "")
	ctx := context.Background()

	b.Run("cache_hit", func(b *testing.B) {
		if err := ext.EnsureCache(ctx, "sample.jpg", "benchhit", domain.FormatJPG, 1); err != nil {
			b.Fatalf("warmup EnsureCache failed: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if err := ext.EnsureCache(ctx, "sample.jpg", "benchhit", domain.FormatJPG, 1); err != nil {
				b.Fatalf("EnsureCache hit failed: %v", err)
			}
		}
	})

	b.Run("generate_thumb", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			hash := fmt.Sprintf("benchgen_%d", i)
			if err := ext.EnsureCache(ctx, "sample.jpg", hash, domain.FormatJPG, 1); err != nil {
				b.Fatalf("EnsureCache generate failed: %v", err)
			}
		}
	})
}

func writeBenchFile(tb testing.TB, root, rel string, data []byte) {
	tb.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		tb.Fatalf("mkdir %q: %v", full, err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		tb.Fatalf("write %q: %v", full, err)
	}
}

func encodeBenchJPEG(tb testing.TB, w, h int) []byte {
	tb.Helper()
	return encodeTestJPEG(&testing.T{}, w, h)
}
