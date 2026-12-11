package fs

import (
	"errors"
	iofs "io/fs"
	"os"
	"strings"
	"testing"
)

func TestErrorsCompatibilityAndDistinctness(t *testing.T) {
	pe := &PathError{Op: "stat", Path: "a/b.txt", Err: ErrNotFound}
	if !errors.Is(pe, ErrNotFound) {
		t.Fatal("PathError should match ErrNotFound")
	}
	if !errors.Is(pe, os.ErrNotExist) {
		t.Fatal("PathError{Err: ErrNotFound} should match os.ErrNotExist")
	}
	if !errors.Is(pe, iofs.ErrNotExist) {
		t.Fatal("PathError{Err: ErrNotFound} should match io/fs.ErrNotExist")
	}
	if !strings.Contains(pe.Error(), "stat") || !strings.Contains(pe.Error(), "a/b.txt") {
		t.Fatalf("PathError.Error() = %q, want op and path", pe.Error())
	}

	if !errors.Is(ErrInvalidPath, iofs.ErrInvalid) {
		t.Fatal("ErrInvalidPath should match io/fs.ErrInvalid")
	}
	if !errors.Is(ErrInvalidArgument, iofs.ErrInvalid) {
		t.Fatal("ErrInvalidArgument should match io/fs.ErrInvalid")
	}
	if errors.Is(ErrInvalidPath, ErrInvalidArgument) {
		t.Fatal("ErrInvalidPath must not match ErrInvalidArgument")
	}
	if errors.Is(ErrInvalidArgument, ErrInvalidPath) {
		t.Fatal("ErrInvalidArgument must not match ErrInvalidPath")
	}
	if !errors.Is(ErrAlreadyExists, os.ErrExist) {
		t.Fatal("ErrAlreadyExists should match os.ErrExist")
	}
	if !errors.Is(ErrPermission, os.ErrPermission) {
		t.Fatal("ErrPermission should match os.ErrPermission")
	}
	if !errors.Is(ErrUnsupported, errors.ErrUnsupported) {
		t.Fatal("ErrUnsupported should match errors.ErrUnsupported")
	}
}
