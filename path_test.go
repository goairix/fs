package fs

import (
	"errors"
	"testing"
)

func TestCleanPath(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"/", ""},
		{"///", ""},
		{"a", "a"},
		{"/a/b/", "a/b"},
		{"/a//b///c.txt", "a/b/c.txt"},
		{"dir/中文 文件+1.txt", "dir/中文 文件+1.txt"},
		{"a..b/c", "a..b/c"},
		{".hidden/file", ".hidden/file"},
	}
	for _, tc := range valid {
		got, err := CleanPath(tc.in)
		if err != nil {
			t.Errorf("CleanPath(%q) error = %v, want %q", tc.in, err, tc.want)
			continue
		}
		if got != tc.want {
			t.Errorf("CleanPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		".",
		"..",
		"../a",
		"a/../b",
		"a/./b",
		"./a",
		"a/..",
		"a\\b",
		"a\x00b",
	}
	for _, in := range invalid {
		if got, err := CleanPath(in); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("CleanPath(%q) = (%q, %v), want ErrInvalidPath", in, got, err)
		}
	}
}

func TestPathScope(t *testing.T) {
	if _, err := NewPathScope("../escape"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("NewPathScope(../escape) err = %v, want ErrInvalidPath", err)
	}

	scope, err := NewPathScope("/tenant/a/")
	if err != nil {
		t.Fatal(err)
	}
	if scope.SubPath() != "tenant/a" {
		t.Fatalf("SubPath() = %q, want tenant/a", scope.SubPath())
	}

	got, err := scope.ToBackend("x/y")
	if err != nil || got != "tenant/a/x/y" {
		t.Fatalf("ToBackend(x/y) = (%q, %v), want tenant/a/x/y", got, err)
	}
	got, err = scope.ToBackend("")
	if err != nil || got != "tenant/a" {
		t.Fatalf("ToBackend('') = (%q, %v), want tenant/a", got, err)
	}
	pref, err := scope.ToBackendPrefix("")
	if err != nil || pref != "tenant/a/" {
		t.Fatalf("ToBackendPrefix('') = (%q, %v), want tenant/a/", pref, err)
	}
	pref, err = scope.ToBackendPrefix("sub/dir")
	if err != nil || pref != "tenant/a/sub/dir/" {
		t.Fatalf("ToBackendPrefix(sub/dir) = (%q, %v), want tenant/a/sub/dir/", pref, err)
	}

	if logical, ok := scope.FromBackend("tenant/a/x/y"); !ok || logical != "x/y" {
		t.Fatalf("FromBackend(tenant/a/x/y) = (%q, %v), want (x/y, true)", logical, ok)
	}
	if logical, ok := scope.FromBackend("tenant/a/dir/"); !ok || logical != "dir" {
		t.Fatalf("FromBackend(tenant/a/dir/) = (%q, %v), want (dir, true)", logical, ok)
	}
	if logical, ok := scope.FromBackend("tenant/a/"); !ok || logical != "" {
		t.Fatalf("FromBackend(tenant/a/) = (%q, %v), want ('', true)", logical, ok)
	}
	if logical, ok := scope.FromBackend("tenant/ab/x"); ok {
		t.Fatalf("FromBackend(tenant/ab/x) = (%q, true), want false", logical)
	}
	if logical, ok := scope.FromBackend("other/x"); ok {
		t.Fatalf("FromBackend(other/x) = (%q, true), want false", logical)
	}

	emptyScope, err := NewPathScope("")
	if err != nil {
		t.Fatal(err)
	}
	if pref, err = emptyScope.ToBackendPrefix(""); err != nil || pref != "" {
		t.Fatalf("emptyScope.ToBackendPrefix('') = (%q, %v), want ''", pref, err)
	}
	if logical, ok := emptyScope.FromBackend("/a/b/"); !ok || logical != "a/b" {
		t.Fatalf("emptyScope.FromBackend(/a/b/) = (%q, %v), want (a/b, true)", logical, ok)
	}
}
