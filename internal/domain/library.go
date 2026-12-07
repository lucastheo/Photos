package domain

import (
	"errors"
	"fmt"
	"strings"
)

// LibraryRoot represents a configured read-only media library root directory
// mapped to an optional NFC-normalized virtual top-level folder prefix.
type LibraryRoot struct {
	// Name is the virtual top-level folder prefix (empty for a single unnamed root).
	Name string
	// Path is the configured filesystem directory path for this root.
	Path string
}

// ValidateLibraryRootName validates and NFC-normalizes a library root alias/name.
// It rejects empty names, dot segments, leading dots, "@eaDir", and path/separator characters.
func ValidateLibraryRootName(raw string) (string, error) {
	name := NormalizeNFC(strings.TrimSpace(raw))
	if name == "" {
		return "", errors.New("library root name cannot be empty")
	}
	if name == "." || name == ".." || name == "@eaDir" || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("invalid library root name %q", raw)
	}
	if strings.ContainsAny(name, `/\:`+"\x00") {
		return "", fmt.Errorf("library root name %q contains invalid characters", raw)
	}
	return name, nil
}

// JoinRootRelativePath prepends an optional virtual root name to an inner relative path,
// returning an NFC-normalized library-relative path.
func JoinRootRelativePath(rootName, innerRelativePath string) string {
	inner := NormalizeRelativePath(innerRelativePath)
	root := NormalizeRelativePath(rootName)
	if root == "" {
		return inner
	}
	if inner == "" {
		return root
	}
	return root + "/" + inner
}

// ResolveLibraryPath maps a stored library-relative path to its owning LibraryRoot
// and inner path relative to that root's directory on disk.
func ResolveLibraryPath(roots []LibraryRoot, relativePath string) (LibraryRoot, string, bool) {
	norm := NormalizeRelativePath(relativePath)
	if norm == "" || len(roots) == 0 {
		return LibraryRoot{}, "", false
	}
	if len(roots) == 1 && roots[0].Name == "" {
		return roots[0], norm, true
	}
	prefix, rest, ok := strings.Cut(norm, "/")
	if !ok || rest == "" {
		return LibraryRoot{}, "", false
	}
	for _, r := range roots {
		if r.Name != "" && r.Name == prefix {
			return r, rest, true
		}
	}
	return LibraryRoot{}, "", false
}

// RootNameForPath returns the matching LibraryRoot.Name for relativePath, or "".
func RootNameForPath(roots []LibraryRoot, relativePath string) string {
	root, _, ok := ResolveLibraryPath(roots, relativePath)
	if !ok {
		return ""
	}
	return root.Name
}
