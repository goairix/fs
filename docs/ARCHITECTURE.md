# fs v2 架构与技术文档

本文档系统介绍 `github.com/goairix/fs/v2` 的项目定位、多模块架构、接口与能力模型、跨驱动统一语义、核心特性实现、各存储驱动细节以及测试与扩展指南。

> 如果你希望从业务需求出发快速了解各能力的使用场景、选型对比与完整代码示例，请先阅读 **[能力全景与应用场景实战指南 (docs/GUIDE.md)](GUIDE.md)**。

---

## 目录

1. [项目定位与设计哲学](#1-项目定位与设计哲学)
2. [仓库与多模块架构](#2-仓库与多模块架构)
3. [接口体系与能力模型](#3-接口体系与能力模型)
4. [跨驱动统一语义契约](#4-跨驱动统一语义契约)
5. [核心特性与实现机制](#5-核心特性与实现机制)
6. [存储驱动详解与配置参考](#6-存储驱动详解与配置参考)
7. [测试体系、CI 与发布流程](#7-测试体系ci-与发布流程)
8. [扩展指南：编写自定义驱动](#8-扩展指南编写自定义驱动)

---

## 1. 项目定位与设计哲学

`fs v2` 是面向 **Go 1.25+** 的统一文件系统与对象存储抽象库，旨在让业务代码以同一套接口无缝操作本地磁盘、内存文件系统以及主流云对象存储（AWS S3、MinIO、阿里云 OSS、华为云 OBS、腾讯云 COS）。

设计遵循五项核心原则：

1. **根模块零第三方依赖**
   `github.com/goairix/fs/v2` 仅依赖 Go 标准库，内置核心接口、流式上传器、迭代器、`io/fs` 适配器、内存实现 `memfs`、一致性测试套件 `fstest` 以及基于 `os.Root` 的本地驱动 `driver/local`。
2. **云存储驱动按需独立引入**
   每个云厂商驱动均为独立 Go 子模块（`driver/<name>/v2`），业务只引入自己使用的云 SDK，杜绝依赖树膨胀与版本冲突。
3. **小核心 + 可选能力接口（杜绝半实现）**
   核心接口 `fs.FS` 仅保留所有后端都能忠实实现的基础能力并在 v2 周期内冻结；分片上传、URL 签名、元数据更新、批量删除、原生文件句柄等高级能力拆分为独立接口，通过 `fs.As*` 安全探测，避免返回“静默空操作”或运行时才暴露的 `NotImplemented`。
4. **跨驱动语义严格一致**
   所有内置驱动与第三方驱动共享同一套路径、错误、ByteRange、目录、分页、时间精度与 `SubPath` 隔离契约，并通过 `fstest` 自动化验证。
5. **流式优先、内存有界与安全默认**
   大文件上传、目录批量拷贝与删除均采用流式/有界并发处理；本地驱动通过 Go 1.24+ `os.Root` 实现内核级符号链接逃逸防护。

---

## 2. 仓库与多模块架构

### 2.1 架构总览

```mermaid
flowchart TB
    App["业务应用"]

    subgraph Root["根模块: github.com/goairix/fs/v2 (零第三方依赖)"]
        Core["核心抽象与工具<br/>FS / 8 个可选能力接口 / 委托协议 / Options / PathScope / Errors<br/>Sub / Upload / Download / CopyBetween / OpenWriter / IterList / ToIOFS / MIME"]
        Crypto["cryptofs<br/>分块 AES-256-GCM 透明加密"]
        Local["driver/local<br/>os.Root 沙箱 + MultipartStorage 接口"]
        Mem["memfs<br/>纯内存参考实现"]
        Test["fstest<br/>跨驱动契约测试套件"]
    end

    subgraph Obs["独立可观测性子模块"]
        OTel["observability/otel/v2<br/>OpenTelemetry Tracing & Metrics"]
    end

    subgraph Cloud["独立云驱动子模块 (按需引入)"]
        S3["driver/s3/v2<br/>aws-sdk-go-v2"]
        MinIO["driver/minio/v2<br/>minio-go/v7"]
        OSS["driver/alioss/v2<br/>alibabacloud-oss-go-sdk-v2"]
        OBS["driver/hwobs/v2<br/>huaweicloud-sdk-go-obs"]
        COS["driver/txcos/v2<br/>cos-go-sdk-v5"]
    end

    App --> Core
    App -.-> Crypto
    App -.-> OTel
    App -.-> Local
    App -.-> Mem
    App -.-> Cloud
    Crypto --> Core
    OTel --> Core
    Local --> Core
    Mem --> Core
    S3 --> Core
    MinIO --> Core
    OSS --> Core
    OBS --> Core
    COS --> Core
    Test -.契约验证.-> Crypto
    Test -.契约验证.-> OTel
    Test -.契约验证.-> Local
    Test -.契约验证.-> Mem
    Test -.契约验证.-> Cloud
```

### 2.2 目录结构

```text
.
├── fs.go                 # 核心接口 FS、8 个可选能力接口、XxxProvider 委托与 fs.As* 探测
├── types.go              # ObjectInfo、ListResult、ByteRange、Metadata、Tags、StorageClass、PostPolicy
├── errors.go             # 10 个标准哨兵错误与 PathError
├── option.go             # 操作级强类型 Option 体系与默认值/上限常量
├── path.go               # CleanPath 与 PathScope（SubPath 双向映射）
├── sub.go                # 多租户子作用域视图 fs.Sub
├── progress.go           # 统一串行单调进度跟踪器 fs.WithProgress
├── upload.go             # 通用流式并发分片上传器 fs.Upload
├── download.go           # 并发分片下载与断点续传 fs.Download / fs.DownloadToFile
├── copy_between.go       # 跨驱动流式迁移 fs.CopyBetween
├── writer.go             # 流式写入适配器 fs.OpenWriter
├── walk.go               # 惰性迭代器 fs.IterList 与递归遍历 fs.Walk
├── iofs.go               # 标准库 io/fs 适配器 fs.ToIOFS（实现 io.Seeker 支持 HTTP 206）
├── mime.go               # 扩展名映射与 DetectMIME
├── driver/
│   ├── local/            # 本地文件系统驱动（归属根模块，纯标准库）
│   ├── s3/               # 独立子模块: github.com/goairix/fs/driver/s3/v2
│   ├── minio/            # 独立子模块: github.com/goairix/fs/driver/minio/v2
│   ├── alioss/           # 独立子模块: github.com/goairix/fs/driver/alioss/v2
│   ├── hwobs/            # 独立子模块: github.com/goairix/fs/driver/hwobs/v2
│   └── txcos/            # 独立子模块: github.com/goairix/fs/driver/txcos/v2
├── memfs/                # 纯内存文件系统（归属根模块）
├── cryptofs/             # 透明客户端分块 AES-256-GCM 加密子包（归属根模块，纯标准库）
├── fstest/               # 跨驱动一致性测试套件（归属根模块）
├── observability/
│   └── otel/             # 独立子模块: github.com/goairix/fs/observability/otel/v2
├── examples/             # 各驱动可运行示例程序
└── docs/                 # 架构文档与迁移指南
```

### 2.3 多模块依赖与版本治理

- 所有模块统一要求 `go 1.25.0+`，提交到仓库的 `go.mod` 中**不包含任何本地 `replace` 指令**。
- 本地多模块联调通过 `.gitignore` 忽略的 `go.work` 完成；CI 在运行时动态组装临时 workspace，发布校验阶段使用 `GOWORK=off` 严格验证每个独立模块的真实外部可构建性。
- 版本标签遵循 Go 多模块规范：
  - 根模块：`v2.x.y`（如 `v2.0.0`、`v2.0.0-beta.3`）
  - 云驱动子模块：`driver/<name>/v2.x.y`（如 `driver/s3/v2.0.0`）
  - v0.x 历史维护分支保留在 `release/v0`（`v0.3.14`），与 v2 主线完全隔离。

---

## 3. 接口体系与能力模型

### 3.1 核心接口 `fs.FS`

所有驱动必须完整实现 `fs.FS` 的 13 个正交方法：

```go
type FS interface {
	Put(ctx context.Context, path string, r io.Reader, opts ...PutOption) error
	Get(ctx context.Context, path string, opts ...GetOption) (io.ReadCloser, error)
	Stat(ctx context.Context, path string) (*ObjectInfo, error)
	Exists(ctx context.Context, path string) (bool, error)
	Delete(ctx context.Context, path string) error
	Copy(ctx context.Context, src, dst string) error
	Move(ctx context.Context, src, dst string) error

	List(ctx context.Context, dir string, opts ...ListOption) (*ListResult, error)
	Mkdir(ctx context.Context, dir string) error
	DeleteDir(ctx context.Context, dir string, opts ...DirOption) error
	CopyDir(ctx context.Context, src, dst string, opts ...DirOption) error
	MoveDir(ctx context.Context, src, dst string, opts ...DirOption) error

	Close() error
}
```

### 3.2 可选能力接口与探测函数

通过顶层 `fs.As*` 辅助函数进行运行时能力探测，调用方无需直接写类型断言：

| 可选接口 | 探测函数 | 核心方法 | 适用场景 |
| --- | --- | --- | --- |
| `fs.MultipartUploader` | `fs.AsMultipartUploader` | `InitMultipart`、`UploadPart`、`CompleteMultipart`、`AbortMultipart`、`ListMultiparts`、`ListParts` | 大文件分片上传、断点续传、直传编排 |
| `fs.URLResolver` | `fs.AsURLResolver` | `URL`、`ParsePath` | 生成对象访问 URL 及反解逻辑路径 |
| `fs.URLSigner` | `fs.AsURLSigner` | `SignGetURL`、`SignPutURL` | 私有桶临时下载/客户端直传预签名 |
| `fs.PostPolicySigner` | `fs.AsPostPolicySigner` | `SignPostPolicy` | 浏览器/客户端 `multipart/form-data` 表单直传策略签名 |
| `fs.MetadataUpdater` | `fs.AsMetadataUpdater` | `GetMetadata`、`SetMetadata` | 读写对象自定义 `x-*-meta-*` 头 |
| `fs.Tagger` | `fs.AsTagger` | `GetTags`、`SetTags`、`DeleteTags` | 读写与删除对象标签（生命周期/成本分摊） |
| `fs.BatchDeleter` | `fs.AsBatchDeleter` | `DeleteBatch` | 批量删除（云存储按 1000/批分批提交） |
| `fs.NativeFileFS` | `fs.AsNativeFileFS` | `OpenFile` | 获取支持随机读写的 POSIX 原生 `fs.File` 句柄 |

### 3.3 驱动能力矩阵

| 驱动 | `FS` | `MultipartUploader` | `URLResolver` | `URLSigner` | `PostPolicySigner` | `MetadataUpdater` | `Tagger` | `BatchDeleter` | `NativeFileFS` | `WithStorageClass` |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| `memfs` | ✅ | ✅ | ✅（模拟） | ✅（模拟） | ✅（模拟） | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/local` | ✅ | ✅ | 条件（`BaseURL != ""`） | ❌ | ❌ | ❌ | ❌ | ✅ | ✅ | 忽略 |
| `driver/s3/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/minio/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/alioss/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/hwobs/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |
| `driver/txcos/v2` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ |

> **为什么 `driver/local` 仅在配置 `BaseURL` 时实现 `URLResolver`？**
> 当未配置 `BaseURL` 时，本地磁盘并不具备对外可访问的 HTTP URL；`local.New` 返回不含 `URLResolver` 方法集的实例，使 `fs.AsURLResolver(drv)` 准确返回 `false`，严格贯彻“宁可不实现，不做半实现”。

### 3.4 操作级强类型 Options 体系

不同操作使用独立 Option 接口（`PutOption`、`GetOption`、`ListOption`、`DirOption`、`URLOption`、`MultipartInitOption`、`MultipartListOption`、`MetadataOption`、`UploadOption`），通用选项（如 `WithContentType`）通过具名类型同时实现多个 Option 接口，在编译期阻止非法选项误传：

| 选项函数 | 适用操作 | 默认值 / 边界 |
| --- | --- | --- |
| `WithContentType(v)` | `Put` / `Upload` / `InitMultipart` / `SetMetadata` / `URL` / `Sign*` | 按扩展名自动推断，回退 `application/octet-stream` |
| `WithContentDisposition(v)` | `Put` / `Upload` / `InitMultipart` / `SetMetadata` / `URL` / `Sign*` | 空 |
| `WithCacheControl(v)` | `Put` / `Upload` / `InitMultipart` / `SetMetadata` | 空 |
| `WithMetadata(m)` | `Put` / `Upload` / `InitMultipart` | 经 `ValidateMetadata` 规范化 |
| `WithContentLength(n)` | `Put` / `Upload` | `-1`（未知长度） |
| `WithFileMode(mode)` | `Put` / `Upload` | 仅本地驱动生效，默认 `0644` |
| `WithRange(offset, length)` | `Get` | `length < 0` 读到末尾；`0` 返回空流 |
| `WithCursor(c)` / `WithLimit(n)` / `WithRecursive(b)` | `List` / `IterList` | `DefaultListLimit = 1000`、`MaxListLimit = 1000` |
| `WithConcurrency(n)` | `CopyDir` / `MoveDir` / `DeleteDir` | `DefaultConcurrency = 4` |
| `WithExpires(d)` / `WithCDNDomain(domain)` | `URL` / `SignGetURL` / `SignPutURL` | `DefaultSignExpires = 15m`、`MaxSignExpires = 7d` |
| `WithPrefix(prefix)` | `ListMultiparts` | 空（列出当前 `SubPath` 下分片） |
| `WithPartSize(n)` / `WithUploadConcurrency(n)` | `Upload` / `CopyBetween` / `Download` | `DefaultPartSize = 8 MiB`（上传下限 `5 MiB`，下载无 5 MiB 下限）、并发 `4` |
| `WithStorageClass(sc)` | `Put` / `Upload` / `InitMultipart` / `CopyBetween` | 内置 `StorageStandard` / `StorageInfrequentAccess` / `StorageArchive` / `StorageColdArchive`，亦支持透传厂商原生枚举 |
| `WithContentLengthRange(min, max)` / `WithContentTypePrefix(prefix)` | `SignPostPolicy` | 表单直传大小范围与 MIME 前缀约束（`WithContentType` 与 `WithContentTypePrefix` 互斥） |

---

## 4. 跨驱动统一语义契约

### 4.1 路径规范与 `SubPath` 透明隔离

- **逻辑路径格式**：统一使用正斜杠 `/` 分隔，无前导与尾随斜杠（根目录表示为 `""`）。
- **非法路径拦截**：`fs.CleanPath` 强制拒绝包含 `\`、NUL 字节（`\x00`）以及 `.` / `..` 路径段的输入，返回包装了 `fs.ErrInvalidPath` 的 `*fs.PathError`。
- **`SubPath` 全链路隔离**：`fs.PathScope` 负责逻辑路径与底层存储 key 的双向转换：
  - 所有入参（`Put`/`Get`/`Stat`/`List`/`Copy`/`InitMultipart`/`ListMultiparts` 等）自动附加 `SubPath` 前缀；
  - 所有出参（`ObjectInfo.Path`、`MultipartUpload.Path`、`URLResolver.ParsePath`）自动剥离 `SubPath`；
  - 落在 `SubPath` 之外的后端 key 或 URL 会被静默过滤或返回 `fs.ErrInvalidArgument`，彻底杜绝跨租户路径泄漏。

### 4.2 统一错误模型

所有驱动均将底层 OS / 云 SDK 错误映射为 `fs` 标准哨兵错误，并通过 `*fs.PathError{Op, Path, Err}` 包装，支持 `errors.Is` 与 `errors.As`：

| 哨兵错误 | 对应标准库 / 语义 |
| --- | --- |
| `fs.ErrNotFound` | 等价 `io/fs.ErrNotExist`，对象或目录不存在（404 / `NoSuchKey`） |
| `fs.ErrAlreadyExists` | 等价 `io/fs.ErrExist` |
| `fs.ErrPermission` | 等价 `io/fs.ErrPermission`，鉴权或权限不足（401 / 403 / `AccessDenied`） |
| `fs.ErrInvalidPath` | 包装 `io/fs.ErrInvalid`，非法路径、越界路径或保留路径 |
| `fs.ErrInvalidArgument` | 包装 `io/fs.ErrInvalid`，非法配置、非法 URL、非 ASCII 元数据等 |
| `fs.ErrInvalidRange` | 非法字节范围（`Offset < 0` 或 `Offset > Size`，对应 HTTP 416） |
| `fs.ErrUnsupported` | 等价 `errors.ErrUnsupported` |
| `fs.ErrIsDir` | 对目录执行了文件专属操作（如 `Get`/`Delete` 目录） |
| `fs.ErrNotDir` | 期望目录但目标为文件 |
| `fs.ErrTooLarge` | 对象大小超过操作允许上限 |

### 4.3 `ByteRange` 边界语义

`fs.SliceRange` 定义了所有驱动一致的字节范围行为：

| 输入条件 | 统一结果 |
| --- | --- |
| `Offset < 0` 或 `Offset > Size` | 返回 `fs.ErrInvalidRange` |
| `Offset == Size`（无论 `Length` 正负或为 0） | 返回空流（0 字节 + `nil` 错误），不报错 |
| `Length == 0` 且 `0 <= Offset <= Size` | 校验对象存在后返回空流 |
| `Length < 0` | 从 `Offset` 读取至文件末尾 |
| `Offset + Length > Size` | 自动截断至文件末尾 |

### 4.4 目录、幂等与时间语义

- **幂等性**：`Mkdir` 对已存在目录返回 `nil`；`Delete` / `DeleteDir` 对不存在目标返回 `nil`；`Copy(a, a)` / `Move(a, a)` / `MoveDir(d, d)` 校验源存在后直接返回 `nil`（不误删源数据）。
- **目录防环**：`CopyDir` / `MoveDir` 禁止将目录拷贝或移动到自身或其子目录下，否则返回 `fs.ErrInvalidPath`。
- **虚拟目录识别**：对象存储中，即使未显式创建目录占位符，只要存在前缀下任意对象，`Stat` 仍准确识别为目录（`IsDir: true`），`Get` / `Delete` 对目录返回 `fs.ErrIsDir`。
- **分页模型**：`List` 返回 `*fs.ListResult{Items, NextCursor, HasMore}`，调用方应始终以 `HasMore` 判断是否继续翻页，`NextCursor` 视为不透明字符串。
- **时间精度统一**：对象存储 `List` XML（常含毫秒）与 `HeadObject` HTTP `Last-Modified`（仅秒级）存在精度差，所有云驱动及 `io/fs` 适配器均将 `ModTime` 统一归一到 **UTC 秒级精度**（`t.UTC().Truncate(time.Second)`），确保 `Stat` 与 `List` 结果一致并通过 `testing/fstest.TestFS`。

### 4.5 元数据语义

- `fs.ValidateMetadata` 强制将 key 转为小写，仅允许 `[a-z0-9-]`，value 仅允许可打印 ASCII（`0x20-0x7E`），确保所有云存储 HTTP Header 兼容。
- `SetMetadata` 替换用户自定义元数据时，必须自动读取并保留对象原有的 `Content-Type`、`Content-Disposition`、`Cache-Control` 等系统头，除非调用方通过 `MetadataOption` 显式覆盖。

---

## 5. 核心特性与实现机制

### 5.1 通用流式上传器 `fs.Upload`

对象存储 HTTP PUT 普遍要求精确的 `Content-Length`（非 seekable 流如 `io.Pipe` / HTTP Body / 压缩流直接传给 SDK 往往触发 chunked 失败或过度缓冲）。`fs.Upload` 实现了低内存、高吞吐的通用上传管线：

```mermaid
flowchart LR
    In["io.Reader"] --> Check{"已知长度且 <= partSize?"}
    Check -->|是| Direct["零缓冲直传 fsys.Put<br/>(携带精确 Content-Length)"]
    Check -->|否| Peek["读取首片 (<= partSize)<br/>+ 独立 1 字节 peek 探测 EOF"]
    Peek --> Single{"流已到达 EOF?"}
    Single -->|是| SinglePut["单次 fsys.Put<br/>(精确 Content-Length, 无分片开销)"]
    Single -->|否| MP{"驱动实现 MultipartUploader?"}
    MP -->|是| Concurrent["InitMultipart + N 并发 UploadPart<br/>(失败自动 AbortMultipart)<br/>+ CompleteMultipart"]
    MP -->|否| Fallback["单流缓冲后 fsys.Put"]
```

关键工程优化：
- **零翻倍分配**：首片恰好分配 `partSize` 字节，并用独立的 1 字节 `peek` 数组判断后续是否还有数据，避免传统 `make([]byte, partSize+1)` 触发 Go 内存分配器从 8 MiB 向上取整至 16 MiB 的翻倍开销。
- **失败自动清理**：任一分片失败或 `ctx` 取消时，使用 `context.WithoutCancel(ctx)` 调用 `AbortMultipart`，防止在云端遗留孤儿分片。
- **自动分片上限保护**：超过 10,000 片的大文件可通过 `ComputePartSize` 自动放大分片尺寸。

### 5.2 流式写入器 `fs.OpenWriter`

`fs.OpenWriter(ctx, fsys, path, opts...)` 基于 `io.Pipe` 将任意 `fs.FS` 适配为标准 `io.WriteCloser`：
- 后台 goroutine 流式消费 `PipeReader` 并调用 `fsys.Put`；
- 通过 `context.AfterFunc` 监听 `ctx` 取消并立刻关闭双向管道，避免写入端永久阻塞；
- `Close()` 幂等且同步等待底层 `Put` 完成，将真实上传错误返回给调用方。

### 5.3 惰性迭代与标准库 `io/fs` 互操作

- **`fs.IterList`**：基于 Go 1.23+ `iter.Seq2[ObjectInfo, error]`，按需逐页拉取，`for` 循环中途 `break` 后立刻停止，不再请求后续分页。
- **`fs.Walk`**：基于 `IterList(..., WithRecursive(true))` 递归遍历目录。
- **`fs.ToIOFS`**：将任意 `fs.FS` 适配为标准库 `io/fs.FS`（同时实现 `ReadDirFS`、`StatFS`、`ReadFileFS`），可直接对接 `http.FS`、`html/template.ParseFS` 等标准库生态；全驱动均已通过 Go 官方 `testing/fstest.TestFS` 严苛测试。

### 5.4 大对象服务端分片拷贝与流式目录操作

- **超大对象拷贝**：单次 `CopyObject` 在 S3/MinIO/OBS/COS 上限为 **5 GiB**、在阿里云 OSS 上限为 **1 GiB**。所有云驱动在 `Copy`、`CopyDir`、`SetMetadata` 中均先检查对象大小，超限时自动切换为服务端分片拷贝（`UploadPartCopy` / `CopyPart` / `ComposeObject`），无需下载到本地。
- **流式目录删拷**：`DeleteDir` 与 `CopyDir` 在列举分页的同时边翻页边批删/边投递并发拷贝队列（受 `WithConcurrency` 信号量限制并响应 `ctx.Done()`），即使百万级对象目录也保持常量级内存占用。

### 5.5 生命周期与连接管理

- 所有驱动的 `Close()` 均为并发安全且幂等；关闭后的操作统一返回包装了 `io/fs.ErrClosed` 的错误。
- `driver/minio` 取消分页/删除通道时通过 `done` 通道及时通知生产者退出，杜绝 goroutine 泄漏；`driver/txcos` 排空残余 HTTP 响应体以复用 HTTP/1.1 Keep-Alive 连接，并在 `Close()` 时释放自建 `http.Client` 空闲连接。

### 5.6 多租户子视图、跨驱动迁移、并发下载与可观测性（v2.1+）

- **能力委托协议（`XxxProvider`）**：`fs.As*` 探测函数支持“直接断言 → 委托接口（`MultipartUploaderProvider` 等）”两段式探测。装饰器（如 `fs.Sub`、`otel.Wrap` 或业务中间件）只需单一结构体实现 `fs.FS` 并按需实现 `AsXxx()`，即可精确透传底层能力而不会误暴露未实现的接口。
  - 契约：经装饰器包装后必须通过 `fs.As*` 探测能力（裸类型断言会返回 `false`）；实现 `AsXxx()` 时禁止对自身调用 `fs.AsXxx(self)`。
- **多租户子视图 `fs.Sub(fsys, subPath)`**：复用底层客户端与连接池，对 13 个核心方法与 6 个可选能力全链路执行 `PathScope` 映射与越界过滤（`ListMultiparts` 空前缀映射为 `subPath/` 防止命中兄弟前缀）。`sub.Close()` **仅关闭子视图自身**，绝不关闭底层父 `FS`。
- **统一进度回调 `fs.WithProgress`**：上传按分片粒度上报（不包装 reader，保留驱动快路径与云 SDK 自动重试）；下载按 64 KiB 步长字节级节流上报；所有回调串行且单调递增。
- **跨驱动流式迁移 `fs.CopyBetween`**：流式衔接 `srcFS.Get` → 长度校验 reader（源流提前截断或超长立即报错并触发目标 Abort）→ `fs.Upload`，默认透传 `ObjectInfo` 中的 `ContentType` 与 `Metadata`（`WithOverwrite(false)` 采用先 `Exists` 再写入的非原子检查）。
- **并发分片下载 `fs.Download` / `fs.DownloadToFile`**：每个 worker 仅使用固定 32 KiB 缓冲流式 `WriteAt`，逐片校验字节数并在多片完成后复核远端 `ETag`/`Size` 防静默拼花；`DownloadToFile` 未开续传时用 `os.CreateTemp` 写入后原子 `Rename`，开启 `WithResume(true)` 且远端有 `ETag` 时每片先 `Sync` 数据文件再原子落盘 `.fsdownload.meta` 支持崩溃续传。
- **OpenTelemetry 装饰器 `observability/otel/v2`**：独立子模块，`otel.Wrap(fsys, opts...)` 自动记录 Trace Span（`fs.<op>`）与低基数 Metrics（`fs.client.operation.duration`、`fs.client.operations`、`fs.client.bytes`，Metric 严禁带 `fs.path` 标签）；`Put`/`UploadPart` 不包装 `io.ReadSeeker`；`Get` 返回流用 `sync.Once` 保证 `Close` 幂等记账；`otel.Wrap(...).Close()` **转发关闭底层 `fsys`**（持有所有权，与 `fs.Sub` 相反）。

### 5.7 表单直传、对象标签、存储类型与透明加密（v2.2+）

- **客户端表单直传 `fs.PostPolicySigner`**：
  - `SignPostPolicy(ctx, path, opts...) (*fs.PostPolicy, error)` 生成 `multipart/form-data` 表单直传地址与签名字段（`URL`、`Method: "POST"`、`Fields`、`ExpiresAt`）；客户端提交时须将 `Fields` 置于 `file` 字段之前；
  - 统一最小交集选项：`WithExpires`、`WithContentLengthRange(min, max)`、`WithContentType`、`WithContentTypePrefix`、`WithMetadata`、`WithCDNDomain`；
  - `WithContentTypePrefix` 仅写入策略 `starts-with` 条件，不在 `Fields` 中预填不完整的 `Content-Type`（由客户端提交真实 MIME 类型）；
  - 各云驱动实现：`s3`（`PresignPostObject`）、`minio`（`PresignedPostPolicy`）、`alioss`（OSS V4 `OSS4-HMAC-SHA256` 表单签名）、`hwobs`（OBS PostObject HMAC-SHA1）、`txcos`（COS PostObject HMAC-SHA1）。
- **对象标签 `fs.Tagger` 与存储类型 `fs.WithStorageClass`**：
  - `Tagger` 提供 `GetTags`、`SetTags`（整组替换，空 map 等价清空）、`DeleteTags`；`fs.ValidateTags` 统一校验单对象最多 10 对、key ≤ 128 字节、value ≤ 256 字节、禁止控制字符；`driver/s3` 在自定义 Endpoint 上对 `PutObjectTagging` 自动挂载 `Content-MD5` 中间件兼容 MinIO/Ceph/COS/OSS；
  - `StorageClass` 枚举映射：

| `fs.StorageClass` | `driver/s3` & `minio` | `driver/alioss` | `driver/hwobs` | `driver/txcos` |
| --- | --- | --- | --- | --- |
| `StorageStandard` | `STANDARD` | `Standard` | `STANDARD` | `STANDARD` |
| `StorageInfrequentAccess` | `STANDARD_IA` | `IA` | `WARM` | `STANDARD_IA` |
| `StorageArchive` | `GLACIER` | `Archive` | `COLD` | `ARCHIVE` |
| `StorageColdArchive` | `DEEP_ARCHIVE` | `ColdArchive` | `DEEP_ARCHIVE` | `DEEP_ARCHIVE` |
| 其他自定义字符串 | 原样透传 | 原样透传 | 原样透传 | 原样透传 |

- **透明客户端加密 `github.com/goairix/fs/v2/cryptofs`**：
  - 归属根模块、纯标准库实现（`crypto/aes`、`crypto/cipher`、`crypto/hkdf`、`crypto/rand`、`crypto/sha256`），零第三方依赖；
  - **密文格式（v1）**：32 字节固定文件头（Magic `"FSCR"` + Version `1` + Flags `0` + `KeyID` + `ChunkSize` 默认 64 KiB + 16 字节随机 `Salt`）+ 分块 AES-256-GCM（每块 ≤ `ChunkSize` 明文 + 16 字节 Tag）；每对象数据密钥通过 `HKDF-SHA256(masterKey, salt)` 派生；Nonce 与 AAD 绑定 `chunkIndex`、`isFinal` 与完整文件头防重排/截断/篡改，且**不绑定对象路径**以确保服务端 `Copy`/`Move` 后仍可解密；
  - **密钥轮换**：通过 `KeyRing{PrimaryID, Keys}` 支持多版本密钥无停机轮换（写入用 `PrimaryID`，读取按头部 `KeyID` 自动选钥，缺失时返回 `ErrUnknownKeyID`）；
  - **透明语义与能力边界**：`Stat`/`List` 自动换算为明文大小；全量 `Get` 仅需 1 次底层请求流式解密；`Get(WithRange)` 自动按块边界换算密文范围支持随机读与 HTTP 206；`Put` 流式加密后委托底层 `fs.Upload` 保留大文件并发分片上传；严格**不暴露** `URLResolver`/`URLSigner`/`PostPolicySigner`/`NativeFileFS`/`MultipartUploader`，仅安全透传 `MetadataUpdater`/`BatchDeleter`/`Tagger`。

---

## 6. 存储驱动详解与配置参考

### 6.1 本地文件系统（`github.com/goairix/fs/v2/driver/local`）

纯标准库实现，归属根模块，零第三方依赖。

- **安全沙箱**：基于 Go `os.Root` 打开 `RootPath`，所有读写、列举、删除、打开句柄操作均受内核级目录沙箱约束，从根源阻断符号链接逃逸与 `..` 路径穿越。
- **原子写入**：`Put` 与 `CompleteMultipart` 均先写入 `<RootPath>/.fs/tmp/` 临时文件，再原子 `Rename` 到目标路径，杜绝并发读到半截文件。
- **内部目录隐藏**：保留目录 `.fs/` 对 `List` 隐藏，且禁止用户路径直接读写 `.fs/`。
- **可插拔分片状态存储**：提供 `local.MultipartStorage` 接口（`Save` / `Get` / `Delete` / `List`），默认内置原子文件实现 `FileMultipartStorage`；多实例共享存储（如 NFS + Redis）场景可由调用方自行实现该接口注入，不在 `fs` 中强绑定 Redis 依赖。

```go
type Config struct {
	RootPath         string           // 必填，沙箱根目录（不存在时自动创建）
	SubPath          string           // 可选，对外部透明的子路径前缀
	TempDir          string           // 可选，分片临时目录，默认 <RootPath>/.fs/multipart/parts
	MultipartStorage MultipartStorage // 可选，分片状态存储器，默认 FileMultipartStorage
	BaseURL          string           // 可选，非空时驱动同时实现 fs.URLResolver
	AccessMode       fs.AccessMode    // 访问模式
}
```

### 6.2 内存文件系统（`github.com/goairix/fs/v2/memfs`）

纯内存、并发安全的参考实现，支持 `FS`、`MultipartUploader`、`URLResolver`、`URLSigner`、`PostPolicySigner`、`MetadataUpdater`、`Tagger`、`BatchDeleter` 与 `WithStorageClass`，可直接替代 mock 用于业务单元测试。

> `memfs` 的 `URL` / `SignGetURL` / `SignPutURL` / `SignPostPolicy` 仅生成格式正确、可被 `ParsePath` 反解或用于契约校验的**模拟地址/表单字段**（签名参数为占位值），不能通过 HTTP 真实访问。

### 6.3 AWS S3 与 S3 兼容存储（`github.com/goairix/fs/driver/s3/v2`）

- **底层 SDK**：`aws-sdk-go-v2/service/s3 v1.118.1`
- **兼容性增强**：
  - 配置自定义 `Endpoint` 时，默认将请求/响应校验和策略设为 `WhenRequired`，以兼容 MinIO、COS、OSS、R2、Ceph 等 S3 兼容服务端；
  - 配置自定义 `Endpoint` 时，`DeleteObjects` 与 `PutObjectTagging` 自动通过 `Finalize` 中间件计算并注入 `Content-MD5`（替代 SDK v1.73+ 默认仅发 `x-amz-checksum-crc32` 的行为），彻底解决 S3 兼容服务端的 `400 MissingContentMD5` 问题；
  - 非 seekable 流带已知长度直传采用 `UNSIGNED-PAYLOAD`；
  - 缓存 `*s3.PresignClient` 减少重复分配；
  - 对自定义 Endpoint 的 `ListMultiparts` 内置空前缀回退与客户端精确过滤。
- **核心配置**：`Region`、`Endpoint`、`AccessKeyID`、`SecretAccessKey`、`SessionToken`、`BucketName`（必填）、`SubPath`、`UsePathStyle`、`AccessMode`、`Transport`、`RequestChecksumCalculation`、`ResponseChecksumValidation`。
- **逃生舱**：`drv.Client() *s3.Client`。

### 6.4 MinIO（`github.com/goairix/fs/driver/minio/v2`）

- **底层 SDK**：`github.com/minio/minio-go/v7 v7.3.0`
- **实现特点**：
  - 使用 `minio.Core.GetObject` 实现精确 HTTP `Range` 读取（规避高层 `Object.Stat()` 剥离 `Range` 头的问题）；
  - 未知长度流分片大小固定为 16 MiB（避免 `minio-go` 默认按 5 TiB 估算导致单次分配 ~550 MiB 缓冲）；
  - 支持 `EnsureBucket: true` 初始化自动建桶；
  - 超 5 GiB 拷贝使用 `ComposeObject` 服务端分片拼装。
- **服务端已知限制说明**：
  MinIO 服务端在 `erasureSets.ListMultipartUploads` 中按完整对象 Key 哈希定位 Erasure Set，设计上不支持目录前缀或跨 Erasure Set 全桶扫描未完成分片。驱动内置了单盘新版 MinIO 的空前缀回退，但在多盘/分布式或早期 MinIO 上，调用 `ListMultiparts` 建议传入精确逻辑对象路径（`fs.WithPrefix("dir/file.bin")`）。
- **逃生舱**：`drv.Client() *minio.Client`。

### 6.5 阿里云 OSS（`github.com/goairix/fs/driver/alioss/v2`）

- **底层 SDK**：官方第二代 SDK `alibabacloud-oss-go-sdk-v2 v1.6.2`（原生支持 V4 签名）。
- **实现特点**：
  - `Region` 为必填参数（V4 签名必需）；未指定 `Endpoint` 时自动按 `Region` 推导；
  - 单次 `CopyObject` 阈值遵循阿里云 1 GiB 上限，超过自动切换 `UploadPartCopy` 分片拷贝；
  - 完整支持 STS `SecurityToken`、`UsePathStyle` 与 CDN 域名替换。
- **逃生舱**：`drv.Client() *oss.Client`。

### 6.6 华为云 OBS（`github.com/goairix/fs/driver/hwobs/v2`）

- **底层 SDK**：`huaweicloud-sdk-go-obs v3.26.6+incompatible`
- **实现特点**：
  - 受限于 OBS SDK 未原生透传 `context.Context`，驱动在每次 SDK 调用前显式检查 `ctx.Err()`，确保取消上下文能够及时短路；
  - 通过自定义请求头精准传递 HTTP `Range`；
  - 超 5 GiB 拷贝自动切换 `CopyPart` 分片拷贝。
- **逃生舱**：`drv.Client() *obs.ObsClient`。

### 6.7 腾讯云 COS（`github.com/goairix/fs/driver/txcos/v2`）

- **底层 SDK**：`cos-go-sdk-v5 v0.7.77`
- **实现特点**：
  - 内置 `zeroBodyTransport`，修正 `cos-go-sdk-v5` 在 0 字节 PUT 时因内部 `TeeReader` 包装退化为 chunked 的问题，保证 0 字节对象与目录占位符发送精确的 `Content-Length: 0`；
  - 正确处理 `GetPresignedURL` 空选项（传递无类型 `nil` 而非 typed-nil 指针）；
  - 每次响应自动排空残余 Body 以复用 HTTP/1.1 Keep-Alive 连接，`Close()` 释放自建连接池；
  - 超 5 GiB 拷贝自动切换 `CopyPart` 分片拷贝。
- **逃生舱**：`drv.Client() *cos.Client`。

### 6.8 S3 兼容生态与云 NAS / CephFS 接入指南

下列对象存储均原生兼容 AWS S3 V4 协议，直接使用 `github.com/goairix/fs/driver/s3/v2` 即可接入（配置自定义 `Endpoint` 后驱动已自动启用 `WhenRequired` 校验和与 `DeleteObjects` `Content-MD5` 兼容中间件）：

| 后端 | `Endpoint` 示例 | `Region` | `UsePathStyle` | 说明 |
| --- | --- | --- | :---: | --- |
| **Ceph RGW** | `https://rgw.internal:7480` | `us-east-1`（按 RGW 配置） | `true` | 内网自建 Ceph 对象存储网关 |
| **Cloudflare R2** | `https://<account_id>.r2.cloudflarestorage.com` | `auto` | `false` | 兼容 S3 V4，支持预签名 URL |
| **Backblaze B2** | `https://s3.<region>.backblazeb2.com` | 如 `us-west-004` | `false` | 原生 S3 兼容 API |
| **火山引擎 TOS（S3 兼容）** | `https://tos-s3-cn-beijing.volces.com` | `cn-beijing` | `false` | 需使用 S3 兼容域名 |
| **七牛云 Kodo（S3 兼容）** | `https://s3-cn-east-1.qiniucs.com` | `cn-east-1` | `false` | 需使用七牛 S3 区域域名 |
| **SeaweedFS / Garage / RustFS** | `http://127.0.0.1:8333` | `us-east-1` | `true` | 轻量 S3 兼容自建集群 |

**云 NAS（阿里云 NAS / 腾讯云 CFS / AWS EFS）与 CephFS 最佳实践**：
- 将 NAS / CephFS 通过 NFS 或 SMB 挂载为宿主机/容器 POSIX 目录后，直接使用 `github.com/goairix/fs/v2/driver/local` 即可；
- 单节点或低并发多节点可将 `RootPath` 与 `TempDir` 均指向同一共享 NAS 挂载点（同一文件系统内 `rename` 保持原子性）；
- 高并发多 Pod 共享 NAS 进行分片上传时，建议由业务侧基于 Redis 或数据库实现 `local.MultipartStorage` 接口并通过 `local.Config.MultipartStorage` 注入。

---

## 7. 测试体系、CI 与发布流程

### 7.1 跨驱动契约测试套件（`fstest`）

`github.com/goairix/fs/v2/fstest` 自动探测驱动实现的能力接口并执行 8 组端到端契约测试：

1. `BasicCRUD`：Put/Get/Stat/Exists/Delete/Copy/Move、0 字节对象、非 seekable 流、自定义元数据、自拷贝/自移动幂等性
2. `ByteRange`：头部/中部/尾部/截断/0 长度/EOF 边界/越界 `ErrInvalidRange`（共 7 个子用例）
3. `InvalidPaths`：拒绝 `..`、`.`、`\`、NUL 字节
4. `DirectoriesAndPagination`：`Mkdir`、分页 `List`（`Limit` + `Cursor`）、`IterList`、`Walk`、`CopyDir`/`MoveDir`（含自包含防环）、`DeleteDir`
5. `ToIOFS`：运行 Go 标准库 `testing/fstest.TestFS` 完整验证
6. `Multipart`：并发 `UploadPart`、`ListMultiparts`、`ListParts`、`CompleteMultipart`、`AbortMultipart`、`fs.Upload`
7. `Capabilities`：按实现自动验证 `URLResolver`、`URLSigner`、`PostPolicySigner`、`MetadataUpdater`（含系统头保留与非 ASCII 校验）、`Tagger`、`BatchDeleter`
8. `SubPathIsolation`：验证 `SubPath` 对 `Stat`/`List`/`URL`/`ParsePath`/`ListMultiparts` 的全链路透明隔离

可选配置：
- `fstest.WithMinPartSize(n)`：调整分片测试大小（本地/内存单测可设为 `1`，云存储默认 `fs.MinPartSize = 5 MiB`）
- `fstest.WithSubPathCheck(fn)`：启用 `SubPathIsolation` 验证
- `fstest.WithExactMultipartPrefix()`：对不支持目录前缀 `ListMultipartUploads` 的后端（如分布式/早期 MinIO）使用精确对象路径验证
- `fstest.WithLivePostPolicyUpload()`：在真实云/MinIO 集成测试中执行真实 `multipart/form-data` HTTP POST 上传与超限 4xx 拦截校验

### 7.2 真实环境集成测试环境变量

所有云驱动集成测试均采用环境变量门控，未配置时自动跳过：

| 驱动 | 测试入口 | 关键环境变量 |
| --- | --- | --- |
| `driver/local` | `TestLocalConformance` | 无需环境变量（直接在 `t.TempDir()` 上运行） |
| `driver/minio` | `TestMinIOIntegration` | `FS_IT_MINIO=1`、`FS_IT_MINIO_ENDPOINT`、`FS_IT_MINIO_ACCESS_KEY`、`FS_IT_MINIO_SECRET_KEY`、`FS_IT_MINIO_BUCKET` |
| `driver/s3`（MinIO） | `TestS3MinIOIntegration` | 同 `FS_IT_MINIO_*` |
| `driver/s3`（公有云） | `TestS3RealCloudIntegration` | `FS_IT_S3_BUCKET`、`FS_IT_S3_REGION`、`FS_IT_S3_ENDPOINT`（可选）、`FS_IT_S3_ACCESS_KEY`、`FS_IT_S3_SECRET_KEY`、`FS_IT_S3_PATH_STYLE`（可选 `1`） |
| `driver/alioss` | `TestAliOSSIntegration` | `FS_IT_ALIOSS_REGION`、`FS_IT_ALIOSS_BUCKET`、`FS_IT_ALIOSS_ACCESS_KEY`、`FS_IT_ALIOSS_SECRET_KEY`、`FS_IT_ALIOSS_ENDPOINT`（可选） |
| `driver/hwobs` | `TestHWOBSIntegration` | `FS_IT_HWOBS_ENDPOINT`、`FS_IT_HWOBS_BUCKET`、`FS_IT_HWOBS_ACCESS_KEY`、`FS_IT_HWOBS_SECRET_KEY` |
| `driver/txcos` | `TestTXCOSIntegration` | `FS_IT_TXCOS_BUCKET_URL`、`FS_IT_TXCOS_SECRET_ID`、`FS_IT_TXCOS_SECRET_KEY` |

### 7.3 CI 与自动化发布

- **CI（`.github/workflows/test.yml`）**：
  - `root` 任务：校验根 `go.mod` 零 `require` 依赖，在 `GOWORK=off` 下运行 `go vet` 与 `-race` 测试；
  - `drivers` 任务：拉起真实 MinIO 容器，运行全部 5 个云驱动模块的单测、`TestS3MinIOIntegration`、`TestMinIOIntegration` 及 `examples` 构建；
  - `release-workflow` 任务：运行发布脚本单测（`.github/scripts/release_test.sh`）与 `actionlint`。
- **自动发布（`.github/workflows/release.yml`）**：
  - 仅监听 v2 标签（`v2.*`、`driver/*/v2.*`、`observability/*/v2.*`），自动校验 tag 与对应模块代码、生成变更日志并创建 GitHub Release（`-alpha`/`-beta`/`-rc` 自动标记为 Pre-release）。
  - 注意：GitHub Actions 对单次 `git push` 超过 3 个 tag 会跳过工作流触发，批量发布驱动 tag 时需分批推送（每批 ≤ 3 个）。

---

## 8. 扩展指南：编写自定义驱动

任何自定义驱动只需实现 `fs.FS`（以及按需实现可选能力接口），即可使用 `fstest.Run` 在几行代码内完成全量契约验证：

```go
package mydriver_test

import (
	"testing"

	"github.com/goairix/fs/v2"
	"github.com/goairix/fs/v2/fstest"
)

func TestMyDriverConformance(t *testing.T) {
	fstest.Run(
		t,
		func(t *testing.T) fs.FS {
			drv, err := mydriver.New(mydriver.Config{/* ... */})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = drv.Close() })
			return drv
		},
		fstest.WithMinPartSize(fs.MinPartSize),
		fstest.WithSubPathCheck(func(t *testing.T, subPath string) fs.FS {
			drv, err := mydriver.New(mydriver.Config{SubPath: subPath /* ... */})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = drv.Close() })
			return drv
		}),
	)
}
```

实现建议：
1. 复用 `fs.NewPathScope(cfg.SubPath)` 管理路径清洗与 `SubPath` 隔离；
2. 复用 `fs.Apply*Options`、`fs.ValidateMetadata`、`fs.InferContentType`、`fs.SliceRange` 与 `fs.WrapPathError`，减少样板代码并确保边界行为与核心契约一致；
3. 若驱动不支持某项可选能力，不要实现对应接口（让 `fs.As*` 返回 `false`），切勿返回空值或静默忽略。
