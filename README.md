# fs v2

面向 Go 1.25+ 的统一文件系统与对象存储抽象库。

- **根模块零第三方依赖**：`github.com/goairix/fs/v2` 纯标准库实现，内置核心接口、流式上传器、遍历与 `io/fs` 适配器、内存驱动 `memfs`、一致性测试套件 `fstest` 及基于 `os.Root` 沙箱的本地驱动 `driver/local`。
- **云存储驱动按需引入**：S3、MinIO、阿里云 OSS（官方 SDK v2 + V4 签名）、华为云 OBS、腾讯云 COS 均为独立 Go 子模块，互不污染依赖树。
- **小核心 + 可选能力接口**：杜绝半实现与静默空操作；跨驱动统一错误语义、目录语义、`SubPath` 透明隔离与分页模型。
- **大文件与流式友好**：内置 `fs.Upload` 与 `fs.OpenWriter`，未知长度流自动按需缓冲首片或并发分片上传，所有 HTTP PUT 均携带精确 `Content-Length`；超限服务端拷贝自动切换为分片拷贝。

## 模块与安装

要求 **Go 1.25.0+**。

```bash
# 核心模块（包含 driver/local、memfs、fstest，零第三方依赖）
go get github.com/goairix/fs/v2

# 按需安装云存储驱动子模块
go get github.com/goairix/fs/driver/s3/v2
go get github.com/goairix/fs/driver/minio/v2
go get github.com/goairix/fs/driver/alioss/v2
go get github.com/goairix/fs/driver/hwobs/v2
go get github.com/goairix/fs/driver/txcos/v2
```

## 快速开始

### 本地文件系统（`driver/local`）

```go
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"strings"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/driver/local"
)

func main() {
	ctx := context.Background()
	drv, err := local.New(local.Config{
		RootPath: "./data",
		SubPath:  "uploads",
		BaseURL:  "https://files.example.com",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer drv.Close()

	// 写入与读取
	if err := drv.Put(ctx, "docs/hello.txt", strings.NewReader("hello v2"),
		fs.WithContentType("text/plain"),
	); err != nil {
		log.Fatal(err)
	}

	rc, err := drv.Get(ctx, "docs/hello.txt", fs.WithRange(0, 5))
	if err != nil {
		log.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	fmt.Println(string(b)) // "hello"

	// 迭代器遍历（Go 1.23+ range-over-func）
	for entry, err := range fs.IterList(ctx, drv, "", fs.WithRecursive(true)) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(entry.Path, entry.Size)
	}

	// 可选能力检测
	if resolver, ok := fs.AsURLResolver(drv); ok {
		u, _ := resolver.URL(ctx, "docs/hello.txt")
		fmt.Println(u) // https://files.example.com/uploads/docs/hello.txt
	}
}
```

### 流式上传与 `io.WriteCloser`

```go
// 未知长度流：<= 1 片单次 Put（带精确 Content-Length），> 1 片自动并发分片上传
err := fs.Upload(ctx, drv, "archive/backup.tar.gz", unknownLenReader,
	fs.WithPartSize(16<<20),
	fs.WithUploadConcurrency(4),
	fs.WithContentType("application/gzip"),
)

// 将任意驱动适配为 io.WriteCloser
w := fs.OpenWriter(ctx, drv, "exports/report.csv", fs.WithContentType("text/csv"))
_, _ = io.WriteString(w, "id,name\n1,alice\n")
if err := w.Close(); err != nil {
	log.Fatal(err)
}
```

### 适配标准库 `io/fs.FS`

```go
stdFS := fs.ToIOFS(ctx, drv)
data, err := iofs.ReadFile(stdFS, "docs/hello.txt")
```

## 能力矩阵

| 驱动 | `FS` | `MultipartUploader` | `URLResolver` | `URLSigner` | `MetadataUpdater` | `BatchDeleter` | `NativeFileFS` |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| `memfs` | ✅ | ✅ | ❌ | ❌ | ✅ | ✅ | ❌ |
| `driver/local` | ✅ | ✅ | 条件（`BaseURL != ""`） | ❌ | ❌ | ✅ | ✅ |
| `driver/s3/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| `driver/minio/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| `driver/alioss/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| `driver/hwobs/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| `driver/txcos/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |

通过 `fs.AsMultipartUploader`、`fs.AsURLResolver`、`fs.AsURLSigner`、`fs.AsMetadataUpdater`、`fs.AsBatchDeleter`、`fs.AsNativeFileFS` 安全检测能力。

## 测试工具

- `github.com/goairix/fs/v2/memfs`：纯内存参考实现，可直接用于业务单元测试。
- `github.com/goairix/fs/v2/fstest`：驱动一致性测试套件，任何自定义驱动均可通过 `fstest.Run(t, factory)` 验证契约合规性。

## 更多文档与示例

- 从 v0 迁移指南：[docs/MIGRATION_V2.md](docs/MIGRATION_V2.md)
- 各驱动可运行示例：[examples/](examples/)

## License

MIT
