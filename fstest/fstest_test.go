package fstest_test

import (
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/fstest"
	"github.com/goairix/fs/v2/memfs"
)

func TestMemFSConformance(t *testing.T) {
	fstest.Run(
		t,
		func(t *testing.T) fs.FS {
			return memfs.New(memfs.WithMinPartSize(fs.MinPartSize))
		},
		fstest.WithMinPartSize(fs.MinPartSize),
		fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
			return memfs.New(memfs.WithSubPath(subPath), memfs.WithMinPartSize(fs.MinPartSize))
		}),
	)
}
