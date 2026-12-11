package fs

import (
	"context"
	"io"
	iofs "io/fs"
	"path"
	"sort"
	"time"
)

// ToIOFS 将 v2 FS 适配为标准库 io/fs.FS（同时实现 io/fs.StatFS 与 io/fs.ReadDirFS）。
func ToIOFS(ctx context.Context, fsys FS) iofs.FS {
	if ctx == nil {
		ctx = context.Background()
	}
	return &iofsAdapter{ctx: ctx, fsys: fsys}
}

type iofsAdapter struct {
	ctx  context.Context
	fsys FS
}

var (
	_ iofs.FS        = (*iofsAdapter)(nil)
	_ iofs.StatFS    = (*iofsAdapter)(nil)
	_ iofs.ReadDirFS = (*iofsAdapter)(nil)
)

func (a *iofsAdapter) toLogical(op, name string) (string, error) {
	if !iofs.ValidPath(name) {
		return "", &iofs.PathError{Op: op, Path: name, Err: iofs.ErrInvalid}
	}
	if name == "." {
		return "", nil
	}
	return name, nil
}

func (a *iofsAdapter) Open(name string) (iofs.File, error) {
	logical, err := a.toLogical("open", name)
	if err != nil {
		return nil, err
	}
	if logical == "" {
		return &iofsDirFile{
			adapter: a,
			name:    ".",
			logical: "",
			info:    rootDirFileInfo{},
		}, nil
	}
	info, err := a.fsys.Stat(a.ctx, logical)
	if err != nil {
		return nil, &iofs.PathError{Op: "open", Path: name, Err: err}
	}
	if info == nil {
		return nil, &iofs.PathError{Op: "open", Path: name, Err: ErrNotFound}
	}
	if info.IsDir {
		return &iofsDirFile{
			adapter: a,
			name:    name,
			logical: logical,
			info:    objectFileInfo{info: *info},
		}, nil
	}
	rc, err := a.fsys.Get(a.ctx, logical)
	if err != nil {
		return nil, &iofs.PathError{Op: "open", Path: name, Err: err}
	}
	return &iofsRegFile{
		rc:   rc,
		info: objectFileInfo{info: *info},
	}, nil
}

func (a *iofsAdapter) Stat(name string) (iofs.FileInfo, error) {
	logical, err := a.toLogical("stat", name)
	if err != nil {
		return nil, err
	}
	if logical == "" {
		return rootDirFileInfo{}, nil
	}
	info, err := a.fsys.Stat(a.ctx, logical)
	if err != nil {
		return nil, &iofs.PathError{Op: "stat", Path: name, Err: err}
	}
	if info == nil {
		return nil, &iofs.PathError{Op: "stat", Path: name, Err: ErrNotFound}
	}
	return objectFileInfo{info: *info}, nil
}

func (a *iofsAdapter) ReadDir(name string) ([]iofs.DirEntry, error) {
	logical, err := a.toLogical("readdir", name)
	if err != nil {
		return nil, err
	}
	if logical != "" {
		info, serr := a.fsys.Stat(a.ctx, logical)
		if serr != nil {
			return nil, &iofs.PathError{Op: "readdir", Path: name, Err: serr}
		}
		if info == nil {
			return nil, &iofs.PathError{Op: "readdir", Path: name, Err: ErrNotFound}
		}
		if !info.IsDir {
			return nil, &iofs.PathError{Op: "readdir", Path: name, Err: ErrNotDir}
		}
	}
	var entries []iofs.DirEntry
	for item, lerr := range IterList(a.ctx, a.fsys, logical, WithRecursive(false)) {
		if lerr != nil {
			return nil, &iofs.PathError{Op: "readdir", Path: name, Err: lerr}
		}
		entries = append(entries, objectDirEntry{info: item})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})
	return entries, nil
}

type iofsRegFile struct {
	rc   io.ReadCloser
	info objectFileInfo
}

func (f *iofsRegFile) Stat() (iofs.FileInfo, error) { return f.info, nil }
func (f *iofsRegFile) Read(p []byte) (int, error)   { return f.rc.Read(p) }
func (f *iofsRegFile) Close() error                 { return f.rc.Close() }

type iofsDirFile struct {
	adapter *iofsAdapter
	name    string
	logical string
	info    iofs.FileInfo
	loaded  bool
	entries []iofs.DirEntry
	offset  int
	closed  bool
}

var _ iofs.ReadDirFile = (*iofsDirFile)(nil)

func (d *iofsDirFile) Stat() (iofs.FileInfo, error) { return d.info, nil }

func (d *iofsDirFile) Read([]byte) (int, error) {
	return 0, &iofs.PathError{Op: "read", Path: d.name, Err: ErrIsDir}
}

func (d *iofsDirFile) Close() error {
	d.closed = true
	return nil
}

func (d *iofsDirFile) ReadDir(n int) ([]iofs.DirEntry, error) {
	if d.closed {
		return nil, &iofs.PathError{Op: "readdir", Path: d.name, Err: iofs.ErrClosed}
	}
	if !d.loaded {
		entries, err := d.adapter.ReadDir(d.name)
		if err != nil {
			return nil, err
		}
		d.entries = entries
		d.loaded = true
	}
	remaining := len(d.entries) - d.offset
	if n <= 0 {
		if remaining == 0 {
			return nil, nil
		}
		out := d.entries[d.offset:]
		d.offset = len(d.entries)
		return out, nil
	}
	if remaining == 0 {
		return nil, io.EOF
	}
	if n > remaining {
		n = remaining
	}
	out := d.entries[d.offset : d.offset+n]
	d.offset += n
	return out, nil
}

type rootDirFileInfo struct{}

func (rootDirFileInfo) Name() string        { return "." }
func (rootDirFileInfo) Size() int64         { return 0 }
func (rootDirFileInfo) Mode() iofs.FileMode { return iofs.ModeDir | 0555 }
func (rootDirFileInfo) ModTime() time.Time  { return time.Time{} }
func (rootDirFileInfo) IsDir() bool         { return true }
func (rootDirFileInfo) Sys() any            { return nil }

type objectFileInfo struct {
	info ObjectInfo
}

func (o objectFileInfo) Name() string {
	if o.info.Name != "" {
		return o.info.Name
	}
	if o.info.Path == "" {
		return "."
	}
	return path.Base(o.info.Path)
}

func (o objectFileInfo) Size() int64 {
	if o.info.IsDir {
		return 0
	}
	return o.info.Size
}

func (o objectFileInfo) Mode() iofs.FileMode {
	if o.info.Mode != 0 {
		if o.info.IsDir {
			return o.info.Mode | iofs.ModeDir
		}
		return o.info.Mode
	}
	if o.info.IsDir {
		return iofs.ModeDir | 0755
	}
	return 0644
}

func (o objectFileInfo) ModTime() time.Time {
	if o.info.ModTime.IsZero() {
		return time.Time{}
	}
	return o.info.ModTime.UTC().Truncate(time.Second)
}
func (o objectFileInfo) IsDir() bool { return o.info.IsDir }
func (o objectFileInfo) Sys() any    { return o.info }

type objectDirEntry struct {
	info ObjectInfo
}

func (e objectDirEntry) Name() string {
	return objectFileInfo(e).Name()
}

func (e objectDirEntry) IsDir() bool { return e.info.IsDir }

func (e objectDirEntry) Type() iofs.FileMode {
	return objectFileInfo(e).Mode().Type()
}

func (e objectDirEntry) Info() (iofs.FileInfo, error) {
	return objectFileInfo(e), nil
}
