package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/lucastheo/photos/internal/domain"
)

const hashChunkSize = 64 * 1024

// Hasher computes streaming SHA-256 digests for media files confined to configured library roots.
type Hasher struct {
	roots   []domain.LibraryRoot
	workers int
}

// NewHasher creates a Hasher confined to libraryPath with a bounded worker count.
// Non-positive workers default to runtime.NumCPU().
func NewHasher(libraryPath string, workers int) *Hasher {
	return NewHasherWithRoots(normalizeLibraryRoots(libraryPath, nil), workers)
}

// NewHasherWithRoots creates a Hasher across all configured library roots.
// Non-positive workers default to runtime.NumCPU().
func NewHasherWithRoots(roots []domain.LibraryRoot, workers int) *Hasher {
	if workers <= 0 {
		workers = max(1, runtime.NumCPU())
	}
	return &Hasher{
		roots:   normalizeLibraryRoots("", roots),
		workers: workers,
	}
}

// Workers returns the maximum number of concurrent hashing workers.
func (h *Hasher) Workers() int {
	return h.workers
}

// HashFile computes the lowercase SHA-256 hex digest of relativePath within its library root.
func (h *Hasher) HashFile(ctx context.Context, relativePath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	root, f, _, _, err := openRootAndRegular(h.roots, relativePath)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close(); _ = root.Close() }()

	return streamSHA256(ctx, f, relativePath, nil)
}

// HashFiles computes SHA-256 digests for all files in parallel using a bounded worker pool
// and returns a cloned slice with ContentHash populated in the original deterministic order.
func (h *Hasher) HashFiles(ctx context.Context, files []domain.ScannedFile) ([]domain.ScannedFile, error) {
	return h.HashFilesWithProgress(ctx, files, nil, nil)
}

// HashFilesWithProgress computes SHA-256 digests for all files in parallel using a bounded
// worker pool, invoking onBytes for each read chunk and onFileDone as each file completes.
func (h *Hasher) HashFilesWithProgress(
	ctx context.Context,
	files []domain.ScannedFile,
	onBytes func(int64),
	onFileDone func(string),
) ([]domain.ScannedFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return []domain.ScannedFile{}, nil
	}

	opened, closeAll, err := openAllLibraryRoots(h.roots)
	if err != nil {
		return nil, err
	}
	defer closeAll()

	out := slices.Clone(files)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(h.workers)

	for i := range out {
		g.Go(func() error {
			return h.hashOneFile(gctx, opened, &out[i], onBytes, onFileDone)
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

func (h *Hasher) hashOneFile(
	ctx context.Context,
	opened map[string]*os.Root,
	sf *domain.ScannedFile,
	onBytes func(int64),
	onFileDone func(string),
) error {
	libRoot, innerRel, err := resolveInRoots(h.roots, sf.RelativePath)
	if err != nil {
		return err
	}
	root, ok := opened[libRoot.Name]
	if !ok || root == nil {
		return fmt.Errorf("%w: root %q not open", domain.ErrLibraryUnavailable, libRoot.Name)
	}
	sum, err := hashFileInRoot(ctx, root, innerRel, onBytes)
	if err != nil {
		return err
	}
	sf.ContentHash = sum
	if onFileDone != nil {
		onFileDone(sf.RelativePath)
	}
	return nil
}

func openLibraryRoot(libraryPath string) (*os.Root, error) {
	if libraryPath == "" {
		return nil, fmt.Errorf("%w: empty library path", domain.ErrLibraryUnavailable)
	}
	root, err := os.OpenRoot(libraryPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrLibraryUnavailable, err)
	}
	return root, nil
}

func localizeLibraryPath(relativePath string) (string, error) {
	norm := domain.NormalizeRelativePath(relativePath)
	if norm == "" {
		return "", errors.New("relative path cannot be empty")
	}
	local, err := filepath.Localize(norm)
	if err != nil {
		return "", fmt.Errorf("localize relative path %q: %w", relativePath, err)
	}
	return local, nil
}

func resolveSubprocessPath(libraryPath, local string) string {
	joined := filepath.Join(libraryPath, local)
	if strings.HasPrefix(joined, "-") {
		return "." + string(filepath.Separator) + joined
	}
	return joined
}

func openRegularInRoot(root *os.Root, relativePath string) (*os.File, string, error) {
	local, err := localizeLibraryPath(relativePath)
	if err != nil {
		return nil, "", err
	}
	f, err := root.Open(local)
	if err != nil {
		return nil, "", fmt.Errorf("open %q: %w", relativePath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, "", fmt.Errorf("stat %q: %w", relativePath, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, "", fmt.Errorf("%q is not a regular file", relativePath)
	}
	return f, local, nil
}

func hashFileInRoot(ctx context.Context, root *os.Root, relativePath string, onBytes func(int64)) (string, error) {
	f, _, err := openRegularInRoot(root, relativePath)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	return streamSHA256(ctx, f, relativePath, onBytes)
}

func streamSHA256(ctx context.Context, r io.Reader, label string, onBytes func(int64)) (string, error) {
	sum := sha256.New()
	buf := make([]byte, hashChunkSize)

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := r.Read(buf)
		if n > 0 {
			_, _ = sum.Write(buf[:n])
			if onBytes != nil {
				onBytes(int64(n))
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", fmt.Errorf("read %q: %w", label, readErr)
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
