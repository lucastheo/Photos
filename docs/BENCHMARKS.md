# Performance Benchmarks & Scale Verification

This document records the Phase 6 performance optimizations, automated benchmark suite results, real-world 31,474-file library scale verification, and remaining profiling bottlenecks for Photo View Tracker.

---

## 1. Environment & Reproduction

All measurements below were captured on a single local workstation using the pure-Go build (`CGO_ENABLED=0`, `modernc.org/sqlite`):

- **OS:** Linux (WSL2)
- **CPU:** `AMD Ryzen 9 3900XT 12-Core Processor` (`24` hardware threads)
- **Tools installed:** `exiftool` `12.40`, `ffmpeg` `4.4.2`, `heif-convert` (`libheif`)

Run the automated performance suite or the full verification gate locally:

```bash
# Run Go 10k-photo latency/index assertions, Go benchmarks, and Playwright 1,200-photo scale suite
make test-perf

# Run all quality gates (file/function limits, linters, >90% coverage, E2E, and perf)
make check
```

---

## 2. Phase 6 Optimizations Implemented

1. **SQLite Indexing, Pragmas & Batched Persistence**
   - Added covering and partial composite indexes in [002_performance_indexes.sql](../internal/adapter/sqlite/migrations/002_performance_indexes.sql) for default unseen/view-count sorting (`idx_photos_status_views_taken`), folder prefix filtering (`idx_photos_status_folder`), bounding-box GPS queries (`idx_photos_gps`), and emoji tag coverage (`idx_photo_tags_emoji`).
   - Enabled `temp_store(MEMORY)` and `cache_size(-32000)` (~32 MiB page cache) in [db.go](../internal/adapter/sqlite/db.go).
   - Added `CreatePhotosBatch` in [photo_sync.go](../internal/adapter/sqlite/photo_sync.go) so sync writes batches in single transactions with prepared statements instead of per-photo commits.
2. **Parallel Bounded Sync Preparation**
   - Updated [sync_library.go](../internal/usecase/sync_library.go) and [sync_batch.go](../internal/usecase/sync_batch.go) (wired in [main.go](../cmd/phototracker/main.go)) to process new/modified files in 128-file chunks across a bounded worker pool (`WithPrepareWorkers`, deduplicating duplicate `ContentHash` work inside each chunk) and persist chunk progress via `UpdateSyncRun` + `CreatePhotosBatch`.
   - Added `WithMediaErrorHandler` so corrupt/unsupported individual files log warnings and are skipped instead of aborting an entire library scan.
3. **Media Pipeline & Streaming EXIF**
   - Switched EXIF extraction in [exif.go](../internal/adapter/media/exif.go) to native-first metadata extraction before falling back to `exiftool`.
   - Replaced full-file reads in [exif_tiff.go](../internal/adapter/media/exif_tiff.go) with a streaming `bufio.Reader` that stops at JPEG SOS (`0xDA`) / EOI (`0xD9`).
   - Skipped redundant `_preview.jpg` generation in [preview.go](../internal/adapter/media/preview.go) for formats the browser renders natively (`jpg`, `png`, `webp`, `gif`, `mp4`, `mov`) and removed per-thumbnail `f.Sync()` calls.
4. **HTTP Cached Media & Static Asset Headers**
   - Updated [handler_media.go](../internal/adapter/httpapi/handler_media.go) (`openCachedJPEGOrGenerate`) to serve existing cached thumbnails/previews via a single cache-root file open without re-statting or invoking the media extractor.
   - Fixed the immutable asset cache header in [router.go](../internal/adapter/httpapi/router.go) to `"public, max-age=31536000, immutable"`.

---

## 3. Automated Benchmark Suite (`make test-perf`)

### 3.1 SQLite 10,000-Photo Search & Concurrency

Defined in [sqlite_bench_test.go](../internal/adapter/sqlite/sqlite_bench_test.go). Target budget: **`p95 < 25 ms`** on 10,000 logical photos.

| Query / Scenario | `p50` | `p95` | Benchmark (`ns/op`) | Allocations | Query Plan Notes |
| --- | ---: | ---: | ---: | ---: | --- |
| `unseen_default` | `1.18 ms` | `1.97 ms` | `1,349,541` | `250,649 B/op`, `3,081 allocs` | Uses `idx_photos_status_views_taken`; no `TEMP B-TREE FOR ORDER BY` |
| `view_range` | `1.56 ms` | `2.30 ms` | `1,829,647` | `261,807 B/op`, `3,634 allocs` | Covered index scan |
| `emoji_and` | `10.27 ms` | `10.81 ms` | `11,705,740` | `265,513 B/op`, `3,713 allocs` | `USING COVERING INDEX` (`idx_photo_tags_emoji` / `sqlite_autoindex_photo_tags_1`) |
| `untagged` | `6.26 ms` | `6.90 ms` | `7,250,431` | `250,442 B/op`, `3,079 allocs` | Fast anti-join with tag index |
| `formats_cr3_heic` | `8.61 ms` | `9.42 ms` | `9,808,402` | `304,598 B/op`, `3,764 allocs` | `EXISTS` over `photo_files` format index |
| `folder_prefix` | `2.30 ms` | `2.85 ms` | `2,778,175` | `240,274 B/op`, `3,101 allocs` | Uses `idx_photos_status_folder` |
| `has_gps_bbox` | `2.53 ms` | `3.35 ms` | `3,015,735` | `249,450 B/op`, `3,226 allocs` | Uses `idx_photos_gps` |
| `random_seeded` | `4.87 ms` | `5.49 ms` | `5,630,452` | `259,310 B/op`, `3,501 allocs` | Deterministic seeded sort |

- **`BenchmarkViewRepository_ConcurrentRecordView`:** `672,613 ns/op` (`11,659 B/op`, `273 allocs/op`) under WAL mode.

### 3.2 Library Sync Fast-Skip (10,000 Photos)

Defined in [sync_bench_test.go](../internal/usecase/sync_bench_test.go). Target budget: **`< 500 ms`** with `0` files re-hashed.

- **`TestPerfSyncFastSkip10k`:** **`19.44 ms`** (`15,025,924 ns/op`, `8,357,989 B/op`, `10,123 allocs/op`, `0` files hashed).

### 3.3 Media Extraction & Hashing

Defined in [media_bench_test.go](../internal/adapter/media/media_bench_test.go).

| Benchmark | Result | Throughput / Allocations |
| --- | ---: | --- |
| `BenchmarkHasher_HashFiles/workers_1` | `17,263,081 ns/op` | `501.11 MB/s` |
| `BenchmarkHasher_HashFiles/workers_4` | `4,487,179 ns/op` | `1,927.88 MB/s` |
| `BenchmarkHasher_HashFiles/workers_24` | `3,784,734 ns/op` | `2,285.70 MB/s` |
| `BenchmarkEXIFExtractor_NativeJPEG` | `31,027 ns/op` | `35,480 B/op`, `49 allocs/op` |
| `BenchmarkPreviewExtractor_ThumbnailAndCacheHit/cache_hit` | `8,348 ns/op` | `720 B/op`, `10 allocs/op` |
| `BenchmarkPreviewExtractor_ThumbnailAndCacheHit/generate_thumb` | `45,133,474 ns/op` | `11,588,169 B/op`, `121,671 allocs/op` |

### 3.4 HTTP API Handler Budgets

Defined in [httpapi_bench_test.go](../internal/adapter/httpapi/httpapi_bench_test.go).

| Endpoint | `p50` | `p95` | Benchmark (`ns/op`) | Allocations |
| --- | ---: | ---: | ---: | ---: |
| `GET /api/v1/photos` | `151.5 µs` | `649.8 µs` | `31,253` | `70,841 B/op`, `421 allocs/op` |
| `GET /api/v1/photos/{id}/thumbnail` (`200`) | `17.6 µs` | `33.7 µs` | `5,889` | `9,746 B/op`, `50 allocs/op` |
| `GET /api/v1/photos/{id}/thumbnail` (`304 ETag`) | `13.7 µs` | `27.9 µs` | `5,129` | `8,202 B/op`, `46 allocs/op` |
| `GET /api/v1/photos/{id}/preview` (`206 Range`) | `182.4 µs` | `399.2 µs` | `44,659` | `147,566 B/op`, `72 allocs/op` |

### 3.5 Playwright 1,200-Photo UI Scale

Defined in [scale.perf.spec.ts](../e2e/perf/scale.perf.spec.ts) (`e2e/playwright.perf.config.ts`), seeding 1,200 JPEGs against the compiled `phototracker` binary:

- **Seed & full sync (1,200 JPEGs):** `7,550.1 ms`
- **Initial gallery render:** `298.5 ms`
- **Filter toggle max:** `95.8 ms`
- **Pagination navigation:** `200.4 ms`
- **Lightbox open:** `125.1 ms`
- **Lightbox next/prev navigation `p95`:** `63.1 ms` (budget: `< 100 ms`)

### 3.6 Quality Gate Summary (`make check`)

All repository gates pass alongside the performance benchmarks:
- **`make lint-max-file`:** `127` files checked, all `<= 1,000` lines (`<= 60` lines/function via `funlen`).
- **`make lint`:** `golangci-lint` (`0` issues), `eslint`, and `tsc --noEmit` clean.
- **`make test-coverage`:** `93.74%` overall Go coverage (`domain` `100.00%`, `config` `99.19%`, `usecase` `97.65%`, `httpapi` `94.49%`, `media` `91.97%`, `sqlite` `91.05%`); `98.57%` frontend statement coverage (`web/`).
- **`make test-e2e`:** `5/5` E2E specs passed.

---

## 4. Real-World 31,474-File (`363 GB`) Library Verification

The compiled server was also verified against a real **31,474-file (`363 GB`) mixed personal library** stored over a WSL2 `9p` mount.

### 4.1 Library Composition & Sync Output

- **Source files scanned:** `31,474` total (`24,075` JPG, `3,912` CR3, `1,761` HEIC, `889` MP4, `358` MOV, `164` JPEG, `56` DNG, `18` PNG, `15` GIF, plus ignored non-media files)
- **Logical indexing result:** `31,149` supported media files -> **`30,961` logical photos**, `18` `RAW+JPEG` stacks, `170` exact duplicates (`151` duplicate groups)
- **Skipped non-fatal media warnings:** `1,686` total (`1,680` `.heic` + `6` `.jpg`; `0` errors across all `3,912` `.cr3` RAW files and `1,247` video files)
- **Storage & memory footprint:**
  - `photos.db`: **`47 MB`** (`0 B` WAL after graceful `SIGTERM` checkpoint)
  - `cache/`: **`2.5 GB`** (`33,337` cached thumbnail/preview files)
  - Peak server RSS (`VmHWM`) during initial 31k import: **`5,807,108 kB`** (`~5.54 GiB`)
- **Incremental fast-skip re-sync (`31,149` unchanged files over WSL2 `9p`):** **`34.10 s`**, `0` files re-hashed

### 4.2 Live API Latency on 30,961 Photos (`25` Requests Each)

| Endpoint | `p50` | `p95` |
| --- | ---: | ---: |
| `GET /api/v1/photos` | `6.04 ms` | `6.74 ms` |
| `GET /api/v1/photos?exact_views=0` | `7.09 ms` | `9.20 ms` |
| `GET /api/v1/photos?formats=cr3` | `30.61 ms` | `33.71 ms` |
| `GET /api/v1/photos?formats=heic` | `30.97 ms` | `33.11 ms` |
| `GET /api/v1/photos?has_gps=true` | `15.01 ms` | `18.48 ms` |
| `GET /api/v1/photos?sort_by=random&seed=42` | `22.00 ms` | `30.55 ms` |
| `GET /api/v1/library/stats` | `44.35 ms` | `51.23 ms` |
| `GET /api/v1/library/duplicates` | `17.83 ms` | `21.41 ms` |
| `GET /api/v1/library/missing` (observed via `/library` UI load) | — | `946 ms` (single load) |
| `GET /api/v1/photos/{id}/thumbnail` | `4.27 ms` | `6.37 ms` |
| `GET /api/v1/photos/{cr3_id}/preview` | `5.13 ms` | `7.21 ms` |
| `GET /api/v1/photos/{heic_id}/preview` | `9.24 ms` | `12.01 ms` |

### 4.3 Live Browser UI Check on 30,961 Photos

- Gallery banner: `"Showing 30961 of 30961 photos"` (`initialRenderMs = 232.8 ms`)
- Live filter responses: `cr3FilterMs = 88.8 ms`, `heicFilterMs = 122.8 ms`
- Lightbox open: `118.2 ms`
- `/library` view: `totalPhotosStat = "30961"`, `dupRows = 151`

---

## 5. Profiling Findings & Next Optimization Opportunities

Profiling the 31,474-file run exposed four clear bottlenecks for future optimization passes:

1. **Peak RSS (`~5.54 GiB`) & Full-Resolution `NRGBA` Scaling/Rotation**
   - In [preview.go](../internal/adapter/media/preview.go) and [transform.go](../internal/adapter/media/transform.go), `ApplyOrientation` runs **before** `resizeMaxDim`, converting full-resolution `*image.YCbCr` buffers into 4-byte/pixel `*image.NRGBA` images before downscaling.
   - **Opportunity:** Downscale the decoded YCbCr image to target dimensions first and apply EXIF orientation rotation to the 400 px / 1600 px output instead — cutting thumbnail RAM by ~5–10× and speeding up CPU thumbnailing.
2. **Initial Import Double-Read, Chunk Barriers & Early Progress Reporting**
   - In [sync_library.go](../internal/usecase/sync_library.go) and [sync_batch.go](../internal/usecase/sync_batch.go), Step 2 reads every file to compute `SHA-256`, and Step 3 re-opens the same files for EXIF and thumbnail extraction. Additionally, each 128-file chunk waits for the slowest item in the chunk (such as a video transcode), and `sync_runs` reports `scanned_count: 0` until the first chunk completes Step 3.
   - **Opportunity:** Replace chunked barriers with a streaming worker queue, pass open/hashed reads where helpful, and emit periodic Step 1/Step 2 progress updates into `sync_runs`.
3. **`ListMissing` (`946 ms`) & `formats=` (`~33 ms`) Correlated Scans at 31k Scale**
   - In [photo_library.go](../internal/adapter/sqlite/photo_library.go), `ListMissing` uses `OR EXISTS (...)` predicates that defeat indexes and force full scans across all 30,961 rows.
   - In [photo_search.go](../internal/adapter/sqlite/photo_search.go), the `formats=` filter runs a correlated `EXISTS` subquery during `COUNT(*)` (`p95` `33.71 ms` vs `25 ms` synthetic budget).
   - **Opportunity:** Split `ListMissing` into indexed `UNION` queries and evaluate `formats` via a pre-aggregated column or covering index on `photo_files(format, photo_id)`.
4. **Older Ubuntu `libheif 1.12` / `ffmpeg 4.4.2` HEIC Compatibility**
   - On Ubuntu 22.04 (`libheif 1.12`, `ffmpeg 4.4.2`), `1,680` of `1,754` newer iPhone `.heic` files failed primary decoding and triggered the 3-step fallback (`heif-convert` -> `ffmpeg` -> embedded JPEG scan), slowing import and leaving thumbnail fallbacks skipped.
   - **Opportunity:** Ship the runtime Docker image (or host deployments) on Ubuntu 24.04+ / newer `libheif` with modern HEIC profile support.
