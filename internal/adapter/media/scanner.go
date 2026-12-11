package media

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/lucastheo/photos/internal/domain"
)

// Scanner walks one or more read-only media library directories using os.Root
// confinement and delegates parallel SHA-256 content hashing to a bounded Hasher.
type Scanner struct {
	roots  []domain.LibraryRoot
	hasher *Hasher
}

// NewScanner creates a Scanner confined to libraryPath using workers for hashing.
func NewScanner(libraryPath string, workers int) *Scanner {
	return NewScannerWithRoots(normalizeLibraryRoots(libraryPath, nil), workers)
}

// NewScannerWithRoots creates a Scanner across all configured library roots.
func NewScannerWithRoots(roots []domain.LibraryRoot, workers int) *Scanner {
	cloned := normalizeLibraryRoots("", roots)
	return &Scanner{
		roots:  cloned,
		hasher: NewHasherWithRoots(cloned, workers),
	}
}

// FileMatchesMetadata reports whether a disk scan entry matches an indexed PhotoFile
// by normalized relative path, byte size, and UTC modification nanosecond timestamp.
func (s *Scanner) FileMatchesMetadata(scanned domain.ScannedFile, existing domain.PhotoFile) bool {
	if domain.NormalizeRelativePath(scanned.RelativePath) != domain.NormalizeRelativePath(existing.RelativePath) {
		return false
	}
	if scanned.FileSize != existing.FileSize {
		return false
	}
	return scanned.ModTime.UTC().UnixNano() == existing.ModTime.UTC().UnixNano()
}

// Walk traverses all configured library directories and returns supported non-empty
// regular media files sorted deterministically by NFC-normalized RelativePath ascending.
func (s *Scanner) Walk(ctx context.Context) ([]domain.ScannedFile, error) {
	return s.WalkWithProgress(ctx, nil)
}

// WalkWithProgress traverses all configured library directories, invoking onFile
// as each supported non-empty regular media file is discovered, and returns files
// sorted deterministically by NFC-normalized RelativePath ascending.
func (s *Scanner) WalkWithProgress(ctx context.Context, onFile func(relativePath string)) ([]domain.ScannedFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(s.roots) == 0 {
		return nil, fmt.Errorf("%w: empty library path", domain.ErrLibraryUnavailable)
	}

	files := make([]domain.ScannedFile, 0, 64)
	for _, libRoot := range s.roots {
		if err := s.walkSingleRoot(ctx, libRoot, &files, onFile); err != nil {
			return nil, err
		}
	}

	slices.SortFunc(files, func(a, b domain.ScannedFile) int {
		return cmp.Compare(a.RelativePath, b.RelativePath)
	})
	return files, nil
}

func (s *Scanner) walkSingleRoot(
	ctx context.Context,
	libRoot domain.LibraryRoot,
	out *[]domain.ScannedFile,
	onFile func(relativePath string),
) error {
	root, err := openLibraryRoot(libRoot.Path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if err := ensureReadableDirRoot(root); err != nil {
		return err
	}

	return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, entryErr error) error {
		return s.collectWalkEntry(ctx, libRoot.Name, rel, d, entryErr, out, onFile)
	})
}

// HashFile delegates single-file SHA-256 hashing to the underlying Hasher.
func (s *Scanner) HashFile(ctx context.Context, relativePath string) (string, error) {
	return s.hasher.HashFile(ctx, relativePath)
}

// HashFiles delegates bounded parallel SHA-256 hashing to the underlying Hasher.
func (s *Scanner) HashFiles(ctx context.Context, files []domain.ScannedFile) ([]domain.ScannedFile, error) {
	return s.hasher.HashFiles(ctx, files)
}

// HashFilesWithProgress delegates bounded parallel SHA-256 hashing to the underlying
// Hasher while reporting chunk bytes read and completed file paths.
func (s *Scanner) HashFilesWithProgress(
	ctx context.Context,
	files []domain.ScannedFile,
	onBytes func(int64),
	onFileDone func(string),
) ([]domain.ScannedFile, error) {
	return s.hasher.HashFilesWithProgress(ctx, files, onBytes, onFileDone)
}

func ensureReadableDirRoot(root *os.Root) error {
	info, err := root.Stat(".")
	if err != nil {
		return fmt.Errorf("%w: %w", domain.ErrLibraryUnavailable, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: library path is not a directory", domain.ErrLibraryUnavailable)
	}
	return nil
}

func (s *Scanner) collectWalkEntry(
	ctx context.Context,
	rootName, rel string,
	d fs.DirEntry,
	entryErr error,
	out *[]domain.ScannedFile,
	onFile func(relativePath string),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entryErr != nil {
		if rel == "." {
			return fmt.Errorf("%w: %w", domain.ErrLibraryUnavailable, entryErr)
		}
		return entryErr
	}
	if d.IsDir() {
		return filterDirectory(rel, d.Name())
	}
	scanned, ok, err := buildScannedFile(rootName, rel, d)
	if err != nil || !ok {
		return err
	}
	*out = append(*out, scanned)
	if onFile != nil {
		onFile(scanned.RelativePath)
	}
	return nil
}

func filterDirectory(rel, name string) error {
	if rel == "." {
		return nil
	}
	if strings.HasPrefix(name, ".") || name == "@eaDir" {
		return fs.SkipDir
	}
	return nil
}

func buildScannedFile(rootName, rel string, d fs.DirEntry) (domain.ScannedFile, bool, error) {
	if !d.Type().IsRegular() {
		return domain.ScannedFile{}, false, nil
	}
	name := d.Name()
	if strings.HasPrefix(name, ".") {
		return domain.ScannedFile{}, false, nil
	}
	format, mediaType, ok := domain.FormatFromExtension(path.Ext(name))
	if !ok {
		return domain.ScannedFile{}, false, nil
	}
	info, err := d.Info()
	if err != nil {
		return domain.ScannedFile{}, false, fmt.Errorf("stat %q: %w", rel, err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return domain.ScannedFile{}, false, nil
	}
	return makeScannedFile(rootName, rel, name, format, mediaType, info), true, nil
}

func makeScannedFile(
	rootName, rel, name string,
	format domain.MediaFormat,
	mediaType domain.MediaType,
	info fs.FileInfo,
) domain.ScannedFile {
	normRel := domain.JoinRootRelativePath(rootName, rel)
	normName := domain.NormalizeNFC(name)
	folder := domain.NormalizeRelativePath(path.Dir(normRel))
	baseName := strings.TrimSuffix(normName, path.Ext(normName))
	return domain.ScannedFile{
		RelativePath: normRel,
		FileName:     normName,
		FolderPath:   folder,
		BaseName:     baseName,
		Format:       format,
		MediaType:    mediaType,
		FileSize:     info.Size(),
		ModTime:      info.ModTime().UTC(),
	}
}
