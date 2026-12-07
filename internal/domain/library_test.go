package domain_test

import (
	"testing"

	"github.com/lucastheo/photos/internal/domain"
)

func TestValidateLibraryRootName(t *testing.T) {
	t.Parallel()

	t.Run("valid and NFC normalized", func(t *testing.T) {
		t.Parallel()
		got, err := domain.ValidateLibraryRootName("  Cafe\u0301_Photos ")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "Café_Photos" {
			t.Fatalf("got %q, want %q", got, "Café_Photos")
		}
	})

	t.Run("invalid names", func(t *testing.T) {
		t.Parallel()
		cases := []string{
			"",
			"   ",
			".",
			"..",
			".hidden",
			"@eaDir",
			"a/b",
			`a\b`,
			"a:b",
			"bad\x00name",
		}
		for _, raw := range cases {
			if _, err := domain.ValidateLibraryRootName(raw); err == nil {
				t.Fatalf("expected error for %q", raw)
			}
		}
	})
}

func TestJoinRootRelativePath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		root  string
		inner string
		want  string
	}{
		{root: "", inner: "2026/Trip/IMG_01.JPG", want: "2026/Trip/IMG_01.JPG"},
		{root: "", inner: "/Cafe\u0301\\IMG.jpg", want: "Café/IMG.jpg"},
		{root: "camera", inner: "2026/IMG_01.JPG", want: "camera/2026/IMG_01.JPG"},
		{root: "camera", inner: "", want: "camera"},
		{root: "Cafe\u0301", inner: "./sub/a.png", want: "Café/sub/a.png"},
	}
	for _, tc := range cases {
		if got := domain.JoinRootRelativePath(tc.root, tc.inner); got != tc.want {
			t.Fatalf("JoinRootRelativePath(%q, %q) = %q, want %q", tc.root, tc.inner, got, tc.want)
		}
	}
}

func TestResolveLibraryPathAndRootNameForPath(t *testing.T) {
	t.Parallel()

	t.Run("single unnamed root", func(t *testing.T) {
		t.Parallel()
		roots := []domain.LibraryRoot{{Name: "", Path: "/mnt/photos"}}
		root, inner, ok := domain.ResolveLibraryPath(roots, "/2026/Trip/IMG.JPG")
		if !ok || root.Path != "/mnt/photos" || inner != "2026/Trip/IMG.JPG" {
			t.Fatalf("got (%+v, %q, %v)", root, inner, ok)
		}
		if name := domain.RootNameForPath(roots, "2026/Trip/IMG.JPG"); name != "" {
			t.Fatalf("RootNameForPath = %q, want empty", name)
		}
	})

	t.Run("multiple named roots", func(t *testing.T) {
		t.Parallel()
		roots := []domain.LibraryRoot{
			{Name: "camera", Path: "/mnt/cam"},
			{Name: "Café", Path: "/mnt/cafe"},
		}
		root, inner, ok := domain.ResolveLibraryPath(roots, "Cafe\u0301/2026/IMG.CR3")
		if !ok || root.Name != "Café" || root.Path != "/mnt/cafe" || inner != "2026/IMG.CR3" {
			t.Fatalf("got (%+v, %q, %v)", root, inner, ok)
		}
		if name := domain.RootNameForPath(roots, "camera/a.jpg"); name != "camera" {
			t.Fatalf("RootNameForPath = %q, want camera", name)
		}
	})

	t.Run("rejects empty, unknown, or root-only paths", func(t *testing.T) {
		t.Parallel()
		roots := []domain.LibraryRoot{{Name: "camera", Path: "/mnt/cam"}}
		for _, rel := range []string{"", ".", "camera", "camera/", "other/a.jpg"} {
			if _, _, ok := domain.ResolveLibraryPath(roots, rel); ok {
				t.Fatalf("expected ResolveLibraryPath(%q) to fail", rel)
			}
			if name := domain.RootNameForPath(roots, rel); name != "" {
				t.Fatalf("RootNameForPath(%q) = %q, want empty", rel, name)
			}
		}
		if _, _, ok := domain.ResolveLibraryPath(nil, "a.jpg"); ok {
			t.Fatal("expected nil roots to fail")
		}
	})
}
