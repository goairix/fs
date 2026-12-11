package fstest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/goairix/fs/v2"
)

func runDirectories(t *testing.T, fsys fs.FS) {
	ctx := context.Background()

	// Mkdir + idempotent Mkdir + Stat/Exists + Get/Delete return ErrIsDir
	if err := fsys.Mkdir(ctx, "empty_dir"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := fsys.Mkdir(ctx, "empty_dir"); err != nil {
		t.Fatalf("second Mkdir should succeed: %v", err)
	}
	ok, err := fsys.Exists(ctx, "empty_dir")
	if err != nil || !ok {
		t.Fatalf("Exists(empty_dir) = (%v, %v), want (true, nil)", ok, err)
	}
	info, err := fsys.Stat(ctx, "empty_dir")
	if err != nil || !info.IsDir || info.Path != "empty_dir" {
		t.Fatalf("Stat(empty_dir) = (%+v, %v), want IsDir=true", info, err)
	}
	if _, err = fsys.Get(ctx, "empty_dir"); !errors.Is(err, fs.ErrIsDir) {
		t.Fatalf("Get(empty_dir) err = %v, want ErrIsDir", err)
	}
	if err = fsys.Delete(ctx, "empty_dir"); !errors.Is(err, fs.ErrIsDir) {
		t.Fatalf("Delete(empty_dir) err = %v, want ErrIsDir", err)
	}

	// Non-existent dir List returns empty without error
	emptyRes, err := fsys.List(ctx, "no_such_dir")
	if err != nil || len(emptyRes.Items) != 0 || emptyRes.HasMore {
		t.Fatalf("List(no_such_dir) = (%+v, %v), want empty", emptyRes, err)
	}

	// Populate tree for listing and pagination
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("tree/item_%02d.txt", i)
		if err = fsys.Put(ctx, name, strings.NewReader(name)); err != nil {
			t.Fatalf("Put %s: %v", name, err)
		}
	}
	if err = fsys.Put(ctx, "tree/sub_a/nested_1.txt", strings.NewReader("n1")); err != nil {
		t.Fatal(err)
	}
	if err = fsys.Put(ctx, "tree/sub_b/nested_2.txt", strings.NewReader("n2")); err != nil {
		t.Fatal(err)
	}

	// Non-recursive List: direct children (5 files + 2 dirs), sorted, no trailing slashes
	var directPaths []string
	var cursor string
	for {
		var opts []fs.ListOption
		opts = append(opts, fs.WithLimit(2))
		if cursor != "" {
			opts = append(opts, fs.WithCursor(cursor))
		}
		res, lerr := fsys.List(ctx, "tree", opts...)
		if lerr != nil {
			t.Fatalf("List(tree) err = %v", lerr)
		}
		for _, item := range res.Items {
			if strings.HasSuffix(item.Path, "/") {
				t.Fatalf("List item path has trailing slash: %q", item.Path)
			}
			directPaths = append(directPaths, item.Path)
		}
		if !res.HasMore {
			break
		}
		cursor = res.NextCursor
	}
	wantDirect := []string{
		"tree/item_01.txt",
		"tree/item_02.txt",
		"tree/item_03.txt",
		"tree/item_04.txt",
		"tree/item_05.txt",
		"tree/sub_a",
		"tree/sub_b",
	}
	if !slices.Equal(directPaths, wantDirect) {
		t.Fatalf("non-recursive List = %v, want %v", directPaths, wantDirect)
	}

	// Recursive List: files only (no directories), sorted
	var recPaths []string
	for item, lerr := range fs.IterList(ctx, fsys, "tree", fs.WithLimit(3), fs.WithRecursive(true)) {
		if lerr != nil {
			t.Fatalf("IterList recursive err = %v", lerr)
		}
		if item.IsDir {
			t.Fatalf("recursive List returned dir entry: %+v", item)
		}
		recPaths = append(recPaths, item.Path)
	}
	wantRec := []string{
		"tree/item_01.txt",
		"tree/item_02.txt",
		"tree/item_03.txt",
		"tree/item_04.txt",
		"tree/item_05.txt",
		"tree/sub_a/nested_1.txt",
		"tree/sub_b/nested_2.txt",
	}
	if !slices.Equal(recPaths, wantRec) {
		t.Fatalf("recursive List = %v, want %v", recPaths, wantRec)
	}

	// CopyDir & MoveDir reject destination inside source
	if err = fsys.CopyDir(ctx, "tree", "tree/nested_copy"); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("CopyDir(dst inside src) err = %v, want ErrInvalidPath", err)
	}
	if err = fsys.MoveDir(ctx, "tree", "tree/nested_move"); !errors.Is(err, fs.ErrInvalidPath) {
		t.Fatalf("MoveDir(dst inside src) err = %v, want ErrInvalidPath", err)
	}
	if ok, e := fsys.Exists(ctx, "tree/nested_move"); e != nil || ok {
		t.Fatalf("MoveDir(dst inside src) left dirty dir: ok=%v err=%v", ok, e)
	}

	// CopyDir & MoveDir
	if err = fsys.CopyDir(ctx, "tree", "tree_copy", fs.WithConcurrency(2)); err != nil {
		t.Fatalf("CopyDir: %v", err)
	}
	if ok, e := fsys.Exists(ctx, "tree_copy/sub_a/nested_1.txt"); e != nil || !ok {
		t.Fatalf("CopyDir missing nested file: ok=%v err=%v", ok, e)
	}
	if err = fsys.MoveDir(ctx, "tree_copy", "tree_moved", fs.WithConcurrency(2)); err != nil {
		t.Fatalf("MoveDir: %v", err)
	}
	if ok, e := fsys.Exists(ctx, "tree_copy"); e != nil || ok {
		t.Fatalf("MoveDir src still exists: ok=%v err=%v", ok, e)
	}
	if ok, e := fsys.Exists(ctx, "tree_moved/sub_b/nested_2.txt"); e != nil || !ok {
		t.Fatalf("MoveDir dst missing nested file: ok=%v err=%v", ok, e)
	}

	// DeleteDir + idempotent DeleteDir
	if err = fsys.DeleteDir(ctx, "tree_moved"); err != nil {
		t.Fatalf("DeleteDir: %v", err)
	}
	if ok, e := fsys.Exists(ctx, "tree_moved"); e != nil || ok {
		t.Fatalf("DeleteDir left dir behind: ok=%v err=%v", ok, e)
	}
	if err = fsys.DeleteDir(ctx, "tree_moved"); err != nil {
		t.Fatalf("DeleteDir on missing should succeed: %v", err)
	}
}
