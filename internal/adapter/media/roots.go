package media

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/lucastheo/photos/internal/domain"
)

func normalizeLibraryRoots(libraryPath string, roots []domain.LibraryRoot) []domain.LibraryRoot {
	if len(roots) > 0 {
		return slices.Clone(roots)
	}
	if strings.TrimSpace(libraryPath) == "" {
		return nil
	}
	return []domain.LibraryRoot{{Name: "", Path: libraryPath}}
}

func resolveInRoots(roots []domain.LibraryRoot, relativePath string) (domain.LibraryRoot, string, error) {
	if len(roots) == 0 {
		return domain.LibraryRoot{}, "", fmt.Errorf("%w: empty library path", domain.ErrLibraryUnavailable)
	}
	libRoot, innerRel, ok := domain.ResolveLibraryPath(roots, relativePath)
	if !ok {
		return domain.LibraryRoot{}, "", fmt.Errorf("invalid or unknown library path %q", relativePath)
	}
	if _, err := localizeLibraryPath(innerRel); err != nil {
		return domain.LibraryRoot{}, "", err
	}
	return libRoot, innerRel, nil
}

func openRootAndRegular(
	roots []domain.LibraryRoot,
	relativePath string,
) (*os.Root, *os.File, domain.LibraryRoot, string, error) {
	libRoot, innerRel, err := resolveInRoots(roots, relativePath)
	if err != nil {
		return nil, nil, domain.LibraryRoot{}, "", err
	}
	root, err := openLibraryRoot(libRoot.Path)
	if err != nil {
		return nil, nil, domain.LibraryRoot{}, "", err
	}
	f, local, err := openRegularInRoot(root, innerRel)
	if err != nil {
		_ = root.Close()
		return nil, nil, domain.LibraryRoot{}, "", err
	}
	return root, f, libRoot, local, nil
}

func openAllLibraryRoots(roots []domain.LibraryRoot) (map[string]*os.Root, func(), error) {
	if len(roots) == 0 {
		return nil, nil, fmt.Errorf("%w: empty library path", domain.ErrLibraryUnavailable)
	}
	opened := make(map[string]*os.Root, len(roots))
	closeAll := func() {
		for _, root := range opened {
			_ = root.Close()
		}
	}
	for _, r := range roots {
		root, err := openLibraryRoot(r.Path)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		opened[r.Name] = root
	}
	return opened, closeAll, nil
}
