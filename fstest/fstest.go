// Package fstest 提供面向 github.com/goairix/fs/v2 的跨驱动契约测试套件。
// 任意内置或第三方驱动均可通过 fstest.Run 验证自身实现是否符合 v2 统一语义。
package fstest

import (
	"testing"

	"github.com/goairix/fs/v2"
)

// Option 配置契约测试行为。
type Option func(*config)

type config struct {
	minPartSize          int64
	subPathFn            func(t *testing.T, subPath string) fs.FS
	exactMultipartPrefix bool
	livePostPolicyUpload bool
}

// WithMinPartSize 设置分片测试使用的最小分片字节数（默认 5 MiB；mock/本地测试可调小）。
func WithMinPartSize(n int64) Option {
	return func(c *config) {
		if n > 0 {
			c.minPartSize = n
		}
	}
}

// WithSubPathCheck 提供带 SubPath 的驱动构造器，用于验证 SubPath 全链路透明隔离。
func WithSubPathCheck(fn func(t *testing.T, subPath string) fs.FS) Option {
	return func(c *config) {
		c.subPathFn = fn
	}
}

// WithExactMultipartPrefix 指定 ListMultiparts 契约测试使用精确对象路径作为前缀。
// 适用于不支持目录前缀或跨 Erasure Set 空前缀枚举未完成分片的后端（如多盘/分布式或早期版本 MinIO）。
func WithExactMultipartPrefix() Option {
	return func(c *config) {
		c.exactMultipartPrefix = true
	}
}

// WithLivePostPolicyUpload 启用真实 multipart/form-data HTTP POST 直传校验（仅适用于真实云/MinIO 集成测试）。
func WithLivePostPolicyUpload() Option {
	return func(c *config) {
		c.livePostPolicyUpload = true
	}
}

// Run 对 newFS 返回的文件系统实例运行完整契约测试套件（按驱动实际实现的能力接口自动探测）。
func Run(t *testing.T, newFS func(t *testing.T) fs.FS, opts ...Option) {
	t.Helper()
	cfg := config{
		minPartSize: fs.MinPartSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	t.Run("BasicCRUD", func(t *testing.T) {
		runBasicCRUD(t, newFS(t), cfg)
	})
	t.Run("ByteRange", func(t *testing.T) {
		runByteRange(t, newFS(t))
	})
	t.Run("InvalidPaths", func(t *testing.T) {
		runInvalidPaths(t, newFS(t))
	})
	t.Run("DirectoriesAndPagination", func(t *testing.T) {
		runDirectories(t, newFS(t))
	})
	t.Run("ToIOFS", func(t *testing.T) {
		runToIOFS(t, newFS(t))
	})
	t.Run("Multipart", func(t *testing.T) {
		runMultipart(t, newFS(t), cfg)
	})
	t.Run("Capabilities", func(t *testing.T) {
		runCapabilities(t, newFS(t), cfg)
	})
	if cfg.subPathFn != nil {
		t.Run("SubPathIsolation", func(t *testing.T) {
			runSubPathIsolation(t, cfg.subPathFn(t, "/tenant/sub/"), cfg)
		})
	}
}
