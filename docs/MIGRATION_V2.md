# 从 v0 迁移到 v2 指南

`github.com/goairix/fs/v2` 对接口契约、模块拆分、错误语义、目录与分片行为进行了彻底重构。本文档列出从 v0.x 升级到 v2 的所有破坏性变更与对照迁移步骤。

## 1. Go 版本与模块路径变更

- **最低 Go 版本**：`Go 1.25.0+`（利用 `os.Root`、`iter.Seq2`、`context.AfterFunc`、`errors.ErrUnsupported` 等标准库特性）。
- **根模块零第三方依赖**：`github.com/goairix/fs/v2` 仅依赖 Go 标准库，内置核心接口、`memfs`、`fstest` 及纯标准库实现的 `driver/local`。
- **云存储驱动拆分为独立子模块**：按需引入，不再拉取无关云厂商 SDK。

| 驱动 | v0 import 路径 | v2 import 路径 |
| --- | --- | --- |
| 核心包 | `github.com/goairix/fs` | `github.com/goairix/fs/v2` |
| 本地存储 | `github.com/goairix/fs/driver/local` | `github.com/goairix/fs/v2/driver/local` |
| AWS S3 / S3 兼容 | `github.com/goairix/fs/driver/s3` | `github.com/goairix/fs/driver/s3/v2` |
| MinIO | `github.com/goairix/fs/driver/minio` | `github.com/goairix/fs/driver/minio/v2` |
| 阿里云 OSS | `github.com/goairix/fs/driver/alioss` | `github.com/goairix/fs/driver/alioss/v2` |
| 华为云 OBS | `github.com/goairix/fs/driver/hwobs` | `github.com/goairix/fs/driver/hwobs/v2` |
| 腾讯云 COS | `github.com/goairix/fs/driver/txcos` | `github.com/goairix/fs/driver/txcos/v2` |
| 本地 Redis 分片存储 | `github.com/goairix/fs/driver/local/redis` | **已移除**（见第 5 节） |
| NFS 驱动 | `github.com/goairix/fs/driver/nfs` | **v2.0 暂不提供**（后续按需独立子模块发布） |

## 2. 核心接口与方法对照

v2 将核心接口收敛为小而正交的 `fs.FS`，将高级能力拆分为独立的可选能力接口（通过 `fs.As*` 辅助函数检测，**杜绝半实现**）。

| v0 方法 / 类型 | v2 替代方案 | 说明 |
| --- | --- | --- |
| `fs.FileSystem` | `fs.FS` | 核心文件系统接口 |
| `Create(ctx, path)` / `Write(...)` | `Put(ctx, path, r, opts...)` / `fs.Upload(...)` / `fs.OpenWriter(...)` | 流式写入；未知长度由 `fs.Upload` 自动缓冲首片或并发分片 |
| `Uploader().Upload(...)` | `fs.Upload(ctx, fsys, path, r, opts...)` | 通用并发分片上传器，自动适配 `MultipartUploader` |
| `Open(ctx, path)` | `Get(ctx, path, opts...)` | 支持 `fs.WithRange(offset, length)` |
| `OpenFile(ctx, path, flag, perm)` | `fs.AsNativeFileFS(fsys)` → `OpenFile(...)` | 仅本地驱动实现 |
| `Remove(ctx, path)` | `Delete(ctx, path)` | 幂等删除（目标不存在返回 `nil`） |
| `RemoveDir(ctx, dir)` | `DeleteDir(ctx, dir, opts...)` | 幂等递归删除目录 |
| `MakeDir(ctx, dir, mode)` | `Mkdir(ctx, dir)` | 幂等创建目录 |
| `List(ctx, dir)` | `List(ctx, dir, opts...)` / `fs.IterList(...)` / `fs.Walk(...)` | 分页返回 `*fs.ListResult{Items, NextCursor, HasMore}` |
| `FullUrl(ctx, path)` | `fs.AsURLResolver(fsys)` → `URL(ctx, path, opts...)` | 本地驱动仅在配置 `BaseURL` 时实现 |
| `SignFullUrl(ctx, path)` | `fs.AsURLSigner(fsys)` → `SignGetURL` / `SignPutURL` | 仅对象存储驱动实现 |
| `RelativePath(url)` | `URLResolver.ParsePath(rawURL)` | 返回不含 `SubPath` 的逻辑路径 |
| `GetMetadata` / `SetMetadata` | `fs.AsMetadataUpdater(fsys)` | 仅支持自定义元数据的驱动实现；`SetMetadata` 保留原有 `Content-Type` 等系统头 |
| `MultipartUploader()` | `fs.AsMultipartUploader(fsys)` | 直接由驱动实现分片接口 |
| `GetMimeType(ctx, path)` | `fs.DetectMIME(ctx, fsys, path)` | 顶层工具函数，不污染接口 |
| `FileInfo` | `fs.ObjectInfo` | 字段与路径语义跨驱动统一 |

## 3. 行为与契约变化

1. **`SubPath` 对调用方完全透明**：
   - `ObjectInfo.Path`、`ListResult.Items[i].Path`、`MultipartUpload.Path`、`ParsePath` 的返回值均**不再包含** `Config.SubPath` 前缀，且无首尾斜杠。
   - 越界（`SubPath` 之外）的对象不会被列出，`ParsePath` 遇到越界 URL 返回 `fs.ErrInvalidArgument`。
2. **`Delete` 与 `DeleteDir` 幂等**：
   - 删除不存在的文件或目录返回 `nil`，不再返回 `ErrNotFound`。
   - 对目录路径调用 `Delete` 返回 `fs.ErrIsDir`；需删除目录时请调用 `DeleteDir`。
3. **路径规范更严格**：
   - 统一使用 `/` 分隔符；拒绝反斜杠 `\`、连续斜杠 `//`、空字节 `\x00`、以及任何 `..` 越界路径，统一返回 `fs.ErrInvalidPath`。
   - 本地驱动基于 Go 1.25 `os.Root` 沙箱，彻底阻断符号链接逃逸；保留内部目录 `.fs/`（对 `List` 隐藏，用户路径禁止访问）。
4. **元数据键与值规范化**：
   - 元数据 key 自动转为小写，仅允许 `[a-z0-9-]`。
   - 元数据 value 仅允许可打印 ASCII（`0x20-0x7E`）；传入非 ASCII（如中文）将返回 `fs.ErrInvalidArgument`（如需存储非 ASCII 内容请自行 Base64/URL 编码）。
5. **统一哨兵错误**：
   - 所有驱动均将底层错误包装到 `fs.ErrNotFound`、`fs.ErrAlreadyExists`、`fs.ErrPermission`、`fs.ErrInvalidPath`、`fs.ErrInvalidArgument`、`fs.ErrInvalidRange`、`fs.ErrIsDir`、`fs.ErrNotDir`、`fs.ErrUnsupported`、`fs.ErrTooLarge`，支持 `errors.Is` 与 `errors.As(..., &pathErr)`。
6. **大对象服务端拷贝自动分片**：
   - 超过云厂商单次 Copy 上限（AliOSS 1 GiB；S3/MinIO/OBS/COS 5 GiB）的对象，在 `Copy`、`Move`、`CopyDir`、`SetMetadata` 中自动切换为分片拷贝（`UploadPartCopy` / `CopyPart` / `ComposeObject`）。

## 4. 各云驱动配置变化

- **阿里云 OSS（`driver/alioss/v2`）**：
  - 底层升级至官方 `github.com/aliyun/alibabacloud-oss-go-sdk-v2`（默认 V4 签名）。
  - `alioss.Config.Region` 变为**必填项**（例如 `"cn-hangzhou"`），未配置将返回 `fs.ErrInvalidArgument`。
  - `Endpoint` 变为可选项，留空时按 `Region` 自动推导。
- **AWS S3（`driver/s3/v2`）**：
  - 使用 `AccessKeyID` / `SecretAccessKey` / `SessionToken` / `BucketName`；配置自定义 `Endpoint` 时自动采用兼容的 Checksum 策略。
- **MinIO（`driver/minio/v2`）**：
  - 严格遵守 `WithLimit` 分页；未知长度上传不再触发 550 MiB 默认缓冲。
- **华为云 OBS（`driver/hwobs/v2`）**：
  - 每次调用底层 SDK 前检查 `ctx.Err()`；通过自定义 `Range` 头修复 SDK 忽略单字节区间（`bytes=0-0`）与开放末尾区间的问题。
- **腾讯云 COS（`driver/txcos/v2`）**：
  - `copySource` 同时剥离 `http://` 与 `https://`；修复 0 字节 `io.SectionReader` 及 0 字节 PUT 的 `Content-Length: 0` 发送问题。

## 5. `driver/local/redis` 移除说明

v2 坚持**根模块零第三方依赖**且**仓库内不内置任何 Redis 实现**，`driver/local/redis` 已移除。

如需将本地驱动的分片上传状态持久化到 Redis（或数据库等自定义后端），只需在业务侧实现 `local.MultipartStorage` 接口并注入 `local.Config.MultipartStorage`：

```go
type MultipartStorage interface {
    Create(ctx context.Context, state *MultipartState) error
    Get(ctx context.Context, uploadID string) (*MultipartState, error)
    SavePart(ctx context.Context, uploadID string, part fs.MultipartPart) error
    Delete(ctx context.Context, uploadID string) error
    List(ctx context.Context, prefix string) ([]*MultipartState, error)
}
```

`MultipartState` 的 JSON 字段与 v0 保持兼容，业务侧可直接使用现有序列化格式迁移。
