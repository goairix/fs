# fs

[![Go Version](https://img.shields.io/badge/Go-1.25%2B-00ADD8?logo=go)](https://go.dev/)
[![Go Reference](https://pkg.go.dev/badge/github.com/goairix/fs/v2.svg)](https://pkg.go.dev/github.com/goairix/fs/v2)
[![CI](https://github.com/goairix/fs/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/goairix/fs/actions/workflows/test.yml)
[![Release](https://img.shields.io/github/v/release/goairix/fs?sort=semver)](https://github.com/goairix/fs/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

面向 **Go 1.25+** 的统一文件系统与对象存储抽象库——一套正交接口，透明对接本地磁盘、内存文件系统与主流云对象存储。

[详细项目与架构文档](docs/ARCHITECTURE.md) · [v0 → v2 迁移指南](docs/MIGRATION_V2.md) · [可运行示例](examples/) · [更新日志 / Releases](https://github.com/goairix/fs/releases)

---

## 核心特性

- **根模块零第三方依赖**：`github.com/goairix/fs/v2` 纯标准库实现，内置核心接口、流式上传器、迭代器、`io/fs` 适配器、透明分块加密 `cryptofs`、内存实现 `memfs`、一致性测试套件 `fstest` 及本地驱动 `driver/local`。
- **云存储驱动按需独立引入**：AWS S3 / S3 兼容、MinIO、阿里云 OSS（官方 SDK v2 + V4 签名）、华为云 OBS、腾讯云 COS 均为独立 Go 子模块，互不污染依赖树。
- **小核心 + 可选能力接口**：`fs.FS` 保持精简并在 v2 内冻结，高级能力（分片上传、预签名、客户端表单直传 `PostPolicySigner`、对象标签 `Tagger`、存储类型 `WithStorageClass` 等）通过 `fs.As*` 安全探测，杜绝半实现与静默空操作。
- **跨驱动统一语义**：统一路径规范、`SubPath` 全链路透明隔离、标准哨兵错误、`ByteRange` 边界、分页游标、UTC 秒级 `ModTime` 与元数据约束。
- **大文件、加密与流式友好**：内置 `fs.Upload`、`fs.Download` / `fs.DownloadToFile`（并发分片 + ETag 校验断点续传）、`fs.CopyBetween`（跨驱动流式迁移）、`fs.OpenWriter`、`fs.WithProgress` 与 `cryptofs`（纯标准库分块 AES-256-GCM 透明加密，支持随机读与密钥轮换）；超大对象服务端拷贝自动切换分片拷贝；目录批量删拷全程流式低内存。
- **多租户与可观测性**：内置零连接开销的多租户视图 `fs.Sub(fsys, subPath)`；提供独立子模块 `observability/otel/v2` 一行接入 OpenTelemetry Tracing 与低基数 Metrics。
- **安全本地沙箱**：`driver/local` 基于 Go `os.Root` 防止符号链接逃逸，原子写入文件，支持通过 `MultipartStorage` 接口自定义分片状态存储。

---

## 模块与安装

要求 **Go 1.25.0+**。

| 模块 | 说明 | 底层依赖 | 安装命令 |
| --- | --- | --- | --- |
| `github.com/goairix/fs/v2` | 核心接口、工具、`driver/local`、`cryptofs`、`memfs`、`fstest` | 零第三方依赖（纯标准库） | `go get github.com/goairix/fs/v2` |
| `github.com/goairix/fs/driver/s3/v2` | AWS S3 及 S3 兼容存储（R2 / Ceph / MinIO 等） | `aws-sdk-go-v2/service/s3` | `go get github.com/goairix/fs/driver/s3/v2` |
| `github.com/goairix/fs/driver/minio/v2` | MinIO 对象存储 | `minio-go/v7` | `go get github.com/goairix/fs/driver/minio/v2` |
| `github.com/goairix/fs/driver/alioss/v2` | 阿里云 OSS（V4 签名） | `alibabacloud-oss-go-sdk-v2` | `go get github.com/goairix/fs/driver/alioss/v2` |
| `github.com/goairix/fs/driver/hwobs/v2` | 华为云 OBS | `huaweicloud-sdk-go-obs` | `go get github.com/goairix/fs/driver/hwobs/v2` |
| `github.com/goairix/fs/driver/txcos/v2` | 腾讯云 COS | `cos-go-sdk-v5` | `go get github.com/goairix/fs/driver/txcos/v2` |
| `github.com/goairix/fs/observability/otel/v2` | OpenTelemetry Tracing & Metrics 装饰器 | `go.opentelemetry.io/otel` | `go get github.com/goairix/fs/observability/otel/v2` |

---

## 快速开始

### 1. 基础读写、范围读取与遍历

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

	// 写入对象
	if err := drv.Put(ctx, "docs/hello.txt", strings.NewReader("hello fs v2"),
		fs.WithContentType("text/plain"),
	); err != nil {
		log.Fatal(err)
	}

	// 按字节范围读取
	rc, err := drv.Get(ctx, "docs/hello.txt", fs.WithRange(0, 5))
	if err != nil {
		log.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	fmt.Println(string(data)) // hello

	// 惰性分页遍历（Go 1.23+ range-over-func）
	for entry, err := range fs.IterList(ctx, drv, "", fs.WithRecursive(true)) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(entry.Path, entry.Size)
	}

	// 可选能力安全探测
	if resolver, ok := fs.AsURLResolver(drv); ok {
		u, _ := resolver.URL(ctx, "docs/hello.txt")
		fmt.Println(u) // https://files.example.com/uploads/docs/hello.txt
	}
}
```

### 2. 流式大文件上传、写入器与 `io/fs` 适配

```go
// 未知长度流：<= 1 片自动精确 Content-Length 单次 Put，> 1 片自动并发分片上传（支持分片进度回调）
err := fs.Upload(ctx, drv, "archive/backup.tar.gz", unknownLenReader,
	fs.WithPartSize(16<<20),
	fs.WithUploadConcurrency(4),
	fs.WithContentType("application/gzip"),
	fs.WithProgress(func(transferred, total int64) {
		fmt.Printf("uploaded %d / %d bytes\n", transferred, total)
	}),
)

// 并发分片下载到本地文件（支持基于 ETag 校验的断点续传）
_, err = fs.DownloadToFile(ctx, drv, "archive/backup.tar.gz", "./backup.tar.gz",
	fs.WithPartSize(8<<20),
	fs.WithDownloadConcurrency(4),
	fs.WithResume(true),
)

// 跨驱动流式迁移（如 local -> s3，无需落地临时文件）
err = fs.CopyBetween(ctx, localFS, "archive/backup.tar.gz", s3FS, "backups/backup.tar.gz")

// 多租户子视图（复用底层连接池，Close() 仅关闭子视图不关闭底层）
tenantFS, err := fs.Sub(drv, "tenants/acme")
defer tenantFS.Close()

// 将任意驱动适配为流式 io.WriteCloser
w := fs.OpenWriter(ctx, drv, "exports/report.csv", fs.WithContentType("text/csv"))
_, _ = io.WriteString(w, "id,name\n1,alice\n")
if err := w.Close(); err != nil {
	log.Fatal(err)
}

// 适配标准库 io/fs.FS（实现 io.Seeker，可直接对接 http.FileServer 支持 HTTP 206 Range）
stdFS := fs.ToIOFS(ctx, drv)
raw, err := iofs.ReadFile(stdFS, "docs/hello.txt")

// 透明客户端分块 AES-256-GCM 加密（纯标准库，支持 KeyRing 密钥轮换与 HTTP 206 随机读）
ring, _ := cryptofs.NewSingleKey(masterKey32Bytes)
encFS, _ := cryptofs.Wrap(drv, ring)
_ = encFS.Put(ctx, "vault/secret.bin", strings.NewReader("top secret"))

// 客户端表单直传（PostPolicySigner）与对象标签（Tagger）
if ps, ok := fs.AsPostPolicySigner(drv); ok {
	policy, _ := ps.SignPostPolicy(ctx, "uploads/avatar.png",
		fs.WithExpires(10*time.Minute),
		fs.WithContentLengthRange(1, 5<<20),
		fs.WithContentTypePrefix("image/"),
	)
	fmt.Println(policy.URL, policy.Fields)
}
if tg, ok := fs.AsTagger(drv); ok {
	_ = tg.SetTags(ctx, "docs/hello.txt", fs.Tags{"env": "prod", "tier": "hot"})
}
```

更多云驱动（S3 / MinIO / 阿里云 OSS / 华为云 OBS / 腾讯云 COS）完整用法见 [examples/](examples/)。

---

## 驱动能力矩阵

| 驱动 | `FS` | `MultipartUploader` | `URLResolver` | `URLSigner` | `PostPolicySigner` | `MetadataUpdater` | `Tagger` | `BatchDeleter` | `NativeFileFS` | `WithStorageClass` |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| `memfs` | ✅ | ✅ | ✅（模拟） | ✅（模拟） | ✅（模拟） | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/local` | ✅ | ✅ | 条件（`BaseURL != ""`） | ❌ | ❌ | ❌ | ❌ | ✅ | ✅ | 忽略 |
| `driver/s3/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/minio/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/alioss/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/hwobs/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/txcos/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |

使用 `fs.AsMultipartUploader`、`fs.AsURLResolver`、`fs.AsURLSigner`、`fs.AsPostPolicySigner`、`fs.AsMetadataUpdater`、`fs.AsTagger`、`fs.AsBatchDeleter`、`fs.AsNativeFileFS` 进行能力探测（经 `fs.Sub`、`otel.Wrap`、`cryptofs.Wrap` 等装饰器包装后必须使用 `fs.As*`，不要裸类型断言）。

---

## 文档导航

- **[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)**：完整的项目与架构文档，涵盖多模块设计、接口与能力模型、跨驱动统一语义契约、流式上传与并发机制、各云驱动配置与差异说明、测试/发布体系以及自定义驱动开发指南。
- **[docs/MIGRATION_V2.md](docs/MIGRATION_V2.md)**：从 `v0.x` 升级至 `v2` 的破坏性变更与迁移对照表。
- **[examples/](examples/)**：6 种存储驱动（`local`、`s3`、`minio`、`alioss`、`hwobs`、`txcos`）的可运行示例。

---

## 测试与开发

```bash
# 运行根模块（含 driver/local、memfs、fstest）单元测试与竞态检测
GOWORK=off go test -count=1 -race ./...
```

- **业务单元测试**：直接使用内置内存驱动 `github.com/goairix/fs/v2/memfs`。
- **自定义驱动验证**：使用一致性测试套件 `github.com/goairix/fs/v2/fstest`，通过 `fstest.Run(t, factory)` 一键验证契约合规性。
- **真实云/MinIO 集成测试**：支持通过 `FS_IT_*` 环境变量运行真实后端全量契约测试，详细变量列表见 [docs/ARCHITECTURE.md#72-真实环境集成测试环境变量](docs/ARCHITECTURE.md#72-真实环境集成测试环境变量)。

---

## 版本说明

- **`v2`（当前主开发版本）**：面向 Go 1.25+ 的全新多模块架构，支持独立云驱动子模块。
- **`release/v0`（`v0.3.14`）**：旧版单模块分支，已进入维护冻结状态，新项目请直接使用 `v2`。

---

## Contributing

欢迎提交 Issue 和 Pull Request！本地开发建议先启用仓库内置 Git Hooks（自动执行格式检查、`go.mod` 约束、`go vet`/`shadow`/`golangci-lint` 与 Conventional Commits 校验）：

```bash
git config core.hooksPath .githooks
```

提交代码前请确保：

1. 根模块保持零第三方依赖（`go.mod` 无 `require`）；
2. 新增或修改驱动行为通过 `fstest` 契约测试与 `go test -race ./...`；
3. 各模块 `go.mod` 不包含本地 `replace` 指令。

---

## License

本项目采用 [MIT License](LICENSE) 开源许可。
