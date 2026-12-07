package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lucastheo/photos/internal/domain"
)

type parsedRootEntry struct {
	alias    string
	hasAlias bool
	path     string
	absPath  string
}

// ParseLibraryPaths parses a LIBRARY_PATH specification into validated LibraryRoot entries.
// Multiple paths are separated by os.PathListSeparator (':' on Unix, ';' on Windows),
// and each entry may optionally be prefixed with "alias=/path".
func ParseLibraryPaths(raw string) ([]domain.LibraryRoot, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("LIBRARY_PATH cannot be empty")
	}
	parts := filepath.SplitList(trimmed)
	if len(parts) == 0 {
		return nil, errors.New("LIBRARY_PATH cannot be empty")
	}
	entries := make([]parsedRootEntry, 0, len(parts))
	for _, part := range parts {
		entry, err := parseRootEntry(part)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := checkOverlappingEntries(entries); err != nil {
		return nil, err
	}
	return assignRootNames(entries)
}

func parseRootEntry(part string) (parsedRootEntry, error) {
	entry := strings.TrimSpace(part)
	if entry == "" {
		return parsedRootEntry{}, errors.New("LIBRARY_PATH contains an empty entry")
	}
	rawPath := entry
	var alias string
	var hasAlias bool
	if idx := strings.IndexByte(entry, '='); idx >= 0 {
		if idx == 0 {
			return parsedRootEntry{}, fmt.Errorf("LIBRARY_PATH entry %q has empty alias", entry)
		}
		prefix := entry[:idx]
		if !strings.ContainsAny(prefix, `/\:`) {
			validated, err := domain.ValidateLibraryRootName(prefix)
			if err != nil {
				return parsedRootEntry{}, err
			}
			alias = validated
			hasAlias = true
			rawPath = strings.TrimSpace(entry[idx+1:])
			if rawPath == "" {
				return parsedRootEntry{}, fmt.Errorf("LIBRARY_PATH alias %q has empty path", alias)
			}
		}
	}
	absPath, err := filepath.Abs(filepath.Clean(rawPath))
	if err != nil {
		return parsedRootEntry{}, fmt.Errorf("resolve library path %q: %w", rawPath, err)
	}
	return parsedRootEntry{alias: alias, hasAlias: hasAlias, path: rawPath, absPath: absPath}, nil
}

func checkOverlappingEntries(entries []parsedRootEntry) error {
	for i := range entries {
		for j := i + 1; j < len(entries); j++ {
			if err := checkTwoPathsDistinct(entries[i].absPath, entries[j].absPath); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkTwoPathsDistinct(absA, absB string) error {
	if absA == absB {
		return fmt.Errorf("duplicate library path %q", absA)
	}
	if isSubpathOrEqual(absA, absB) || isSubpathOrEqual(absB, absA) {
		return fmt.Errorf("overlapping library paths %q and %q", absA, absB)
	}
	return nil
}

func isSubpathOrEqual(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func assignRootNames(entries []parsedRootEntry) ([]domain.LibraryRoot, error) {
	if len(entries) == 1 && !entries[0].hasAlias {
		return []domain.LibraryRoot{{Name: "", Path: entries[0].path}}, nil
	}
	used := make(map[string]bool, len(entries))
	for _, e := range entries {
		if !e.hasAlias {
			continue
		}
		if used[e.alias] {
			return nil, fmt.Errorf("duplicate library root alias %q", e.alias)
		}
		used[e.alias] = true
	}
	roots := make([]domain.LibraryRoot, len(entries))
	for i, e := range entries {
		if e.hasAlias {
			roots[i] = domain.LibraryRoot{Name: e.alias, Path: e.path}
			continue
		}
		roots[i] = domain.LibraryRoot{Name: allocateAutoRootName(e.absPath, used), Path: e.path}
	}
	return roots, nil
}

func allocateAutoRootName(absPath string, used map[string]bool) string {
	base, err := domain.ValidateLibraryRootName(filepath.Base(absPath))
	if err != nil {
		base = "library"
	}
	if !used[base] {
		used[base] = true
		return base
	}
	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s-%d", base, suffix)
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

func validateDirectRoots(roots []domain.LibraryRoot) ([]domain.LibraryRoot, error) {
	out := slices.Clone(roots)
	entries := make([]parsedRootEntry, len(out))
	used := make(map[string]bool, len(out))
	for i, r := range out {
		trimmedPath := strings.TrimSpace(r.Path)
		if trimmedPath == "" {
			return nil, errors.New("library root path cannot be empty")
		}
		absPath, err := filepath.Abs(filepath.Clean(trimmedPath))
		if err != nil {
			return nil, fmt.Errorf("resolve library path %q: %w", trimmedPath, err)
		}
		name, err := validateDirectRootName(r.Name, len(out), used)
		if err != nil {
			return nil, err
		}
		out[i] = domain.LibraryRoot{Name: name, Path: trimmedPath}
		entries[i] = parsedRootEntry{path: trimmedPath, absPath: absPath}
	}
	if err := checkOverlappingEntries(entries); err != nil {
		return nil, err
	}
	return out, nil
}

func validateDirectRootName(raw string, total int, used map[string]bool) (string, error) {
	if total == 1 && strings.TrimSpace(raw) == "" {
		return "", nil
	}
	name, err := domain.ValidateLibraryRootName(raw)
	if err != nil {
		return "", err
	}
	if used[name] {
		return "", fmt.Errorf("duplicate library root name %q", name)
	}
	used[name] = true
	return name, nil
}
