# fs v2 能力全景与应用场景实战指南

> 如果你想快速搞清楚：**这个库到底有哪些能力？每个能力分别解决什么业务问题？相似 API 之间该怎么选？代码怎么写？** —— 看这一篇就够了。
>
> 如需了解底层多模块设计、跨驱动契约规范或编写自定义驱动，请参阅 [架构与技术文档](ARCHITECTURE.md)。

---

## 目录

- [一、能力全景图：按“我要做什么”反向查找](#一能力全景图按我要做什么反向查找)
- [二、核心概念速览：核心接口 + 可选能力 + 工具 + 装饰器](#二核心概念速览核心接口--可选能力--工具--装饰器)
- [三、易混能力选型对照（别再纠结用哪个）](#三易混能力选型对照别再纠结用哪个)
  - [3.1 上传：`Put` vs `fs.Upload` vs `fs.OpenWriter` vs `MultipartUploader`](#31-上传put-vs-fsupload-vs-fsopenwriter-vs-multipartuploader)
  - [3.2 访问与直传：`URL` vs `SignGetURL` vs `SignPutURL` vs `SignPostPolicy`](#32-访问与直传url-vs-signgeturl-vs-signputurl-vs-signpostpolicy)
  - [3.3 对象附加信息：`Metadata` vs `Tags`](#33-对象附加信息metadata-vs-tags)
  - [3.4 路径隔离：`Config.SubPath` vs `fs.Sub`](#34-路径隔离configsubpath-vs-fssub)
  - [3.5 拷贝：`fsys.Copy` vs `fs.CopyBetween`](#35-拷贝fsyscopy-vs-fscopybetween)
  - [3.6 装饰器叠加顺序：`otel.Wrap` + `fs.Sub` + `cryptofs.Wrap`](#36-装饰器叠加顺序otelwrap--fssub--cryptofswrap)
- [四、12 个真实业务场景实战](#四12-个真实业务场景实战)
  - [场景 1：日常读写、范围读取、MIME 识别与目录管理](#场景-1日常读写范围读取mime-识别与目录管理)
  - [场景 2：大文件与未知长度流上传（带进度条）](#场景-2大文件与未知长度流上传带进度条)
  - [场景 3：大文件并发分片下载与断点续传](#场景-3大文件并发分片下载与断点续传)
  - [场景 4：浏览器 / 小程序表单直传云存储（限制大小与文件类型）](#场景-4浏览器--小程序表单直传云存储限制大小与文件类型)
  - [场景 5：私有文件临时下载链接与 CDN 加速](#场景-5私有文件临时下载链接与-cdn-加速)
  - [场景 6：SaaS 多租户存储隔离](#场景-6saas-多租户存储隔离)
  - [场景 7：敏感数据透明客户端加密与密钥轮换](#场景-7敏感数据透明客户端加密与密钥轮换)
  - [场景 8：冷热数据分层降本与对象标签治理](#场景-8冷热数据分层降本与对象标签治理)
  - [场景 9：跨云 / 本地到云零落地流式迁移](#场景-9跨云--本地到云零落地流式迁移)
  - [场景 10：海量目录惰性遍历与批量清理](#场景-10海量目录惰性遍历与批量清理)
  - [场景 11：对接标准库 `http.FileServer` 实现音视频 HTTP 206 拖动播放](#场景-11对接标准库-httpfileserver-实现音视频-http-206-拖动播放)
  - [场景 12：生产可观测性（OpenTelemetry）与零依赖单元测试](#场景-12生产可观测性opentelemetry与零依赖单元测试)
- [五、常见踩坑与最佳实践（FAQ）](#五常见踩坑与最佳实践faq)

---

## 一、能力全景图：按“我要做什么”反向查找

| 你的业务诉求 | 使用的能力 / 包 | 典型落地场景 |
| --- | --- | --- |
| 一套代码无缝切换本地磁盘和多家云存储 | `fs.FS` + 对应 `driver/*` | 私有化部署用本地/MinIO，公有云用 OSS/COS/OBS/S3 |
| 读写小文件、查元信息、拷贝、移动、管理目录 | `fs.FS` 核心 13 方法 | 头像、附件、配置文件、报表存储 |
| 读取文件指定字节区间（如校验文件头、断点读） | `Get(ctx, p, fs.WithRange(off, len))` | 文件魔数校验、分片预览、日志尾部读取 |
| 上传大文件或不知道总长度的流（HTTP Body、压缩流、导出流） | `fs.Upload` / `fs.OpenWriter` + `fs.WithProgress` | 后台异步导出 Excel/ZIP、转发大附件、视频入库 |
| 高速下载大文件到本地，断网可续传、防文件拼花 | `fs.Download` / `fs.DownloadToFile(WithResume)` | AI 模型权重拉取、大数据快照恢复、离线包分发 |
| 让前端浏览器/小程序直接传文件到云存储，不经过自己服务器带宽 | `fs.AsPostPolicySigner`（表单直传）或 `fs.AsURLSigner`（PUT 直传） | 用户上传图片/视频/文档，服务端控制大小上限与 MIME 类型 |
| 给私有桶文件签发临时下载链接，并走 CDN 加速域名 | `fs.AsURLSigner` + `fs.WithCDNDomain` | 付费内容下载、私密发票/合同预览 |
| 从数据库保存的完整 URL 反解回存储逻辑路径 | `fs.AsURLResolver`（`ParsePath`） | 收到前端传回的 URL 后清理旧头像或做权限校验 |
| 给每个 SaaS 租户/业务模块分配独立子目录，共用一套连接池 | `fs.Sub(fsys, "tenants/"+id)` | 多租户 SaaS、按业务域隔离文件路径防越权 |
| 合同/病历/密钥等敏感文件防云端明文泄露，且要支持密钥轮换 | `github.com/goairix/fs/v2/cryptofs` | 医疗/金融/政务合规加密落盘，仍支持 HTTP 206 随机读 |
| 给冷数据降本（低频/归档/深度归档） | `fs.WithStorageClass(...)` | 审计日志、历史录像、长期合规备份 |
| 给对象打业务标签，配合云厂商生命周期规则自动删除或成本分摊 | `fs.AsTagger`（`GetTags`/`SetTags`/`DeleteTags`） | 临时文件 7 天自动过期、按部门/项目统计存储账单 |
| 修改已有对象的自定义元数据或下载文件名/缓存头 | `fs.AsMetadataUpdater`（`SetMetadata`） | 补写 `Content-Disposition` 强制下载、更新业务追踪字段 |
| 一次批量删除成百上千个文件 | `fs.AsBatchDeleter`（`DeleteBatch`） | 清理过期缓存、删除整个业务批次附件 |
| 把本地/A 云存储里的文件迁移到 B 云存储，不落临时文件 | `fs.CopyBetween` | 跨云容灾、数据上云、多云备份同步 |
| 遍历几十万个文件，找到目标即停、不爆内存 | `fs.IterList` / `fs.Walk` | 存量扫描、按条件抽样审计、异步任务派发 |
| 直接接入 `http.FileServer`、`html/template` 等 Go 标准库 | `fs.ToIOFS` | 静态资源托管、音视频 HTTP 206 拖动播放、模板加载 |
| 获取本地磁盘真实文件句柄做随机读写 / `flock` / `mmap` | `fs.AsNativeFileFS`（仅 `driver/local`） | 本地索引文件、SQLite/临时工作区直接操作 |
| 接入 Jaeger / Prometheus / Grafana 监控耗时、错误率与流量 | `github.com/goairix/fs/observability/otel/v2` | 生产环境慢请求定位、SLA 告警、带宽计量 |
| 写业务单元测试，不依赖磁盘也不连真实云 | `github.com/goairix/fs/v2/memfs` | 秒级并发安全的单元测试 |
| 给自研/第三方驱动做契约合规验收 | `github.com/goairix/fs/v2/fstest` | 验证驱动是否 100% 符合 `fs v2` 行为规范 |

---

## 二、核心概念速览：核心接口 + 可选能力 + 工具 + 装饰器

把 `fs v2` 想象成四层积木，就能瞬间理清所有 API 的位置：

```mermaid
flowchart TB
    L4["第四层：可组合装饰器（按需套在任意 FS 外面）<br/>fs.Sub（多租户隔离） · cryptofs.Wrap（透明加密） · otel.Wrap（可观测性）"]
    L3["第三层：根包通用工具函数（零依赖，自动适配任意 FS）<br/>fs.Upload · fs.OpenWriter · fs.Download / DownloadToFile · fs.CopyBetween · fs.IterList / Walk · fs.ToIOFS · fs.DetectMIME"]
    L2["第二层：8 个可选能力接口（用 fs.As* 探测，后端不支持就不实现）<br/>MultipartUploader · URLResolver · URLSigner · PostPolicySigner · MetadataUpdater · Tagger · BatchDeleter · NativeFileFS"]
    L1["第一层：核心接口 fs.FS（13 个基础方法，所有驱动必实现）<br/>Put / Get / Stat / Exists / Delete / Copy / Move / List / Mkdir / DeleteDir / CopyDir / MoveDir / Close"]
    D["底层驱动（任选其一，接口完全一致）<br/>driver/local · memfs · driver/s3 · driver/minio · driver/alioss · driver/hwobs · driver/txcos"]

    L4 --> L3 --> L2 --> L1 --> D
```

**为什么拆成“核心 13 方法 + 8 个可选接口”？**
因为不是所有存储都有全部能力（例如本地磁盘没有“预签名 URL”和“对象标签”，加密后的文件系统不能暴露密文的预签名 URL）。拆开后：
- 业务函数参数只需要接收 `fs.FS`；
- 需要高级能力时用 `if signer, ok := fs.AsURLSigner(fsys); ok { ... }` 探测；
- **绝不会**出现调了一个方法才在运行时报 `NotImplemented` 或静默啥也没干的尴尬情况。

---

## 三、易混能力选型对照（别再纠结用哪个）

### 3.1 上传：`Put` vs `fs.Upload` vs `fs.OpenWriter` vs `MultipartUploader`

```mermaid
flowchart LR
    Start["我要写入数据"] --> Q1{"是否需要 io.Writer<br/>边生成边写入？<br/>(如 json/csv/zip.NewWriter)"}
    Q1 -->|是| Writer["用 fs.OpenWriter<br/>返回 io.WriteCloser"]
    Q1 -->|否| Q2{"文件可能很大 (> 8 MiB)<br/>或长度未知/需进度条？"}
    Q2 -->|否，小文件且已知内容| Put["直接调 fsys.Put<br/>(如 bytes.NewReader)"]
    Q2 -->|是| Q3{"需要自己控制断点续传<br/>分片状态落库/前端分片直传？"}
    Q3 -->|否，服务端流式传完即可| Upload["用 fs.Upload<br/>自动单次Put或并发分片"]
    Q3 -->|是| MP["用 fs.AsMultipartUploader<br/>手动 Init/UploadPart/Complete"]
```

| 方式 | 适用场景 | 内存占用 | 是否支持进度回调 |
| --- | --- | --- | :---: |
| `fsys.Put` | 小文件（< 8 MiB）、内存中已有 `[]byte`/`*os.File` | 零额外缓冲 | ❌ |
| `fs.Upload` | **服务端通用大文件/未知长度流上传首选**：≤ 1 片走单次 `Put`，> 1 片自动并发分片，失败自动清理孤儿分片 | 有界：`PartSize × (Concurrency + 1)` | ✅（按分片粒度） |
| `fs.OpenWriter` | 需要把 `io.Writer` 传给 `csv.NewWriter` / `zip.NewWriter` / `gzip.NewWriter` / `io.Copy` | 流式管道（`io.Pipe`） | 可配 `PutOption` |
| `MultipartUploader` | 前端大文件分片断点续传编排（前端逐片上传、服务端记录 part/ETag、最后合并） | 由业务控制 | 业务自行统计 |

---

### 3.2 访问与直传：`URL` vs `SignGetURL` vs `SignPutURL` vs `SignPostPolicy`

| 方法 | 所属接口 | 干什么用 | 典型场景 | 能否限制文件大小 / MIME 前缀 |
| --- | --- | --- | --- | :---: |
| `URL` | `URLResolver` | 公开桶返回永久访问地址；私有桶自动退化为 `SignGetURL` | 展示商品图、公开静态资源 | — |
| `SignGetURL` | `URLSigner` | 生成带过期的 HTTP `GET` 下载链接（支持改下载文件名 `WithContentDisposition`、换 CDN 域名） | 私有附件/合同/发票临时下载 | — |
| `SignPutURL` | `URLSigner` | 生成带过期的 HTTP `PUT` 上传链接（客户端直接 `PUT` 二进制 body） | 移动端 App、CLI 工具、后端间点对点传文件 | 仅能固定精确 `Content-Type`，**无法限制大小上限** |
| `SignPostPolicy` | `PostPolicySigner` | 生成 `multipart/form-data` 表单上传地址与签名字段 | **浏览器 / 微信小程序直传首选**：可强约束文件大小区间 `[min, max]`、允许的 `Content-Type` 前缀（如 `image/`）与自定义元数据 | ✅ 完整支持 |

> **一句话选型**：浏览器/小程序让用户选文件直传，优先用 **`SignPostPolicy`**（防止恶意用户传 10 GB 垃圾文件打爆存储）；程序/App 端已知二进制流直传用 **`SignPutURL`**。

---

### 3.3 对象附加信息：`Metadata` vs `Tags`

很多同学分不清对象存储里的 **Metadata（自定义元数据）** 和 **Tags（对象标签）**，两者定位完全不同：

| 维度 | `Metadata`（`WithMetadata` / `MetadataUpdater`） | `Tags`（`Tagger`） |
| --- | --- | --- |
| 底层载体 | HTTP Header（`x-amz-meta-*` / `x-oss-meta-*` 等） | 独立的对象标签子资源（`?tagging`） |
| 字符与格式限制 | Key 自动转小写且仅 `[a-z0-9-]`；**Value 仅允许可打印 ASCII（不能含中文）** | Key 区分大小写，**支持 UTF-8（含中文）**；单对象最多 10 对 |
| 修改成本 | `SetMetadata` 在云端触发一次服务端自我拷贝（大对象自动分片拷贝） | 轻量级独立更新，**无需拷贝对象本体** |
| 读取方式 | 随 `Stat` 自动返回，无需额外请求 | 需单独调用 `GetTags` |
| 典型用途 | 记录业务追踪字段（`trace-id`、`uploader-id`、`sha256`） | **配合云厂商生命周期规则**（如 `ttl=7d` 自动过期删除）、**按项目/部门分摊成本账单**、细粒度 IAM 策略 |

---

### 3.4 路径隔离：`Config.SubPath` vs `fs.Sub`

| 维度 | 驱动初始化 `Config.SubPath` | 运行时视图 `fs.Sub(fsys, subPath)` |
| --- | --- | --- |
| 创建成本 | 新建整套云 SDK 客户端与 HTTP 连接池 | **零连接开销**，复用底层 `fsys` 连接池 |
| 适用场景 | 进程级固定前缀（如整个微服务固定写在 `app-orders/` 下） | **请求级 / 动态多租户隔离**（每个请求按 `tenantID` 派生子视图） |
| `Close()` 行为 | 关闭底层连接池 | **仅关闭子视图本身**，绝不关闭底层 `fsys` |
| 嵌套支持 | 单层 | 支持多层嵌套（如 `Sub(Sub(raw, "tenants/acme"), "projects/p1")`） |

---

### 3.5 拷贝：`fsys.Copy` vs `fs.CopyBetween`

- **同一个存储实例内拷贝** → 用 `fsys.Copy(ctx, src, dst)`：云存储走**服务端内部拷贝**（零出网流量、速度极快，超 1 GiB / 5 GiB 自动切换服务端分片拷贝）。
- **不同存储实例之间拷贝**（如 `local` → `s3`，或 `alioss` → `txcos`，或明文 FS → `cryptofs`）→ 用 `fs.CopyBetween(ctx, srcFS, src, dstFS, dst, opts...)`：边读边传、无需落盘临时文件、内置长度校验防截断，并支持 `WithProgress`、`WithStorageClass`、`WithOverwrite(false)`。

---

### 3.6 装饰器叠加顺序：`otel.Wrap` + `fs.Sub` + `cryptofs.Wrap`

三个装饰器可以自由组合，但**叠加顺序决定了监控看到什么、加密作用于哪一层**：

```mermaid
flowchart LR
    Biz["业务代码"] --> Sub["fs.Sub(fsys, tenantID)<br/>逻辑路径隔离"]
    Sub --> Crypto["cryptofs.Wrap(...)<br/>分块 AES-256-GCM 加解密"]
    Crypto --> OTel["otel.Wrap(...)<br/>记录底层真实 I/O 耗时与密文字节"]
    OTel --> Driver["底层驱动 (s3/oss/local...)"]
```

推荐顺序（从外到内）：
1. **最内层贴驱动放 `otel.Wrap(rawDriver, ...)`**：监控直接反映真实底层存储的每次网络调用耗时、错误分类与实际传输字节数；
2. **中间层放 `cryptofs.Wrap(...)`**（仅敏感业务需要时）：对上层完全透明；若不需要加密则跳过这层；
3. **最外层按请求派生 `fs.Sub(..., "tenants/"+tenantID)`**：每个租户拿自己的轻量视图，`defer tenantFS.Close()` 只关闭租户视图，不会误关底层连接池！

> **注意**：`fs.Sub` 与 `cryptofs.Wrap` 互换顺序（先 `Sub` 再 `cryptofs`）同样可行，但**切记不要在请求结束时对持有全局驱动的 `otel.Wrap` 或 `cryptofs.Wrap` 调用 `Close()`**（它们会转发关闭底层驱动）。

---

## 四、12 个真实业务场景实战

### 场景 1：日常读写、范围读取、MIME 识别与目录管理

**适用**：业务代码只依赖 `fs.FS` 接口，本地开发传 `driver/local`，线上换 `driver/s3` / `driver/alioss` 零改动。

```go
func basicDemo(ctx context.Context, store fs.FS) error {
	// 1. 写入（不传 WithContentType 时自动按后缀推断 MIME）
	if err := store.Put(ctx, "reports/2026/q1.json", strings.NewReader(`{"ok":true}`),
		fs.WithMetadata(fs.Metadata{"source": "billing"}),
	); err != nil {
		return err
	}

	// 2. 查看元信息与错误判断（所有驱动统一哨兵错误）
	info, err := store.Stat(ctx, "reports/2026/q1.json")
	if errors.Is(err, fs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Printf("size=%d ct=%s etag=%s\n", info.Size, info.ContentType, info.ETag)

	// 3. 范围读取（例如只读前 5 个字节）
	rc, err := store.Get(ctx, "reports/2026/q1.json", fs.WithRange(0, 5))
	if err != nil {
		return err
	}
	defer rc.Close()
	head, _ := io.ReadAll(rc)
	fmt.Println(string(head)) // {"ok"

	// 4. 从文件头自动探测真实 MIME（防用户改后缀伪造）
	mimeType, replayReader, err := fs.DetectMIME(bytes.NewReader(head), "q1.json")
	if err != nil {
		return err
	}
	_ = mimeType
	_ = replayReader

	// 5. 同驱动拷贝/移动/目录操作
	_ = store.Copy(ctx, "reports/2026/q1.json", "reports/2026/q1-backup.json")
	_ = store.CopyDir(ctx, "reports/2026", "archive/2026", fs.WithConcurrency(4))
	return nil
}
```

---

### 场景 2：大文件与未知长度流上传（带进度条）

**痛点**：HTTP 上传流、压缩流、数据库流式导出都不知道总大小，直接调用云 SDK `PutObject` 往往因缺少 `Content-Length` 报错或把几百 MB 全缓冲到内存。

**方案**：
- 已有 `io.Reader` → `fs.Upload`（自动 1 片直传 / 多片并发分片，失败自动 Abort）；
- 需要 `io.Writer`（边写边传）→ `fs.OpenWriter`。

```go
// 方案 A：转发 HTTP 请求体或大文件流，附带进度回调
func uploadLargeStream(ctx context.Context, store fs.FS, key string, r io.Reader, size int64) error {
	opts := []fs.UploadOption{
		fs.WithPartSize(16 << 20), // 每片 16 MiB
		fs.WithUploadConcurrency(4),
		fs.WithContentType("application/octet-stream"),
		fs.WithProgress(func(transferred, total int64) {
			if total > 0 {
				fmt.Printf("\ruploading %.1f%% (%d/%d)", float64(transferred)*100/float64(total), transferred, total)
			} else {
				fmt.Printf("\ruploaded %d bytes", transferred)
			}
		}),
	}
	if size >= 0 {
		opts = append(opts, fs.WithContentLength(size))
	}
	return fs.Upload(ctx, store, key, r, opts...)
}

// 方案 B：边生成 CSV 边流式上传到对象存储（零本地临时文件）
func exportCSVToCloud(ctx context.Context, store fs.FS, key string, rows [][]string) error {
	w := fs.OpenWriter(ctx, store, key,
		fs.WithContentType("text/csv; charset=utf-8"),
		fs.WithContentDisposition(`attachment; filename="orders.csv"`),
	)
	cw := csv.NewWriter(w)
	for _, row := range rows {
		if err := cw.Write(row); err != nil {
			_ = w.Close()
			return err
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		_ = w.Close()
		return err
	}
	// 必须检查 w.Close() 的错误，它等待底层上传真正完成
	return w.Close()
}
```

---

### 场景 3：大文件并发分片下载与断点续传

**痛点**：单连接下载几个 GB 的 AI 模型/安装包极慢；中途断网得重头再来；如果下载途中云端文件被覆盖了，简单拼片会产出损坏文件。

**方案**：`fs.DownloadToFile` 内置并发 Range 拉取、固定 32 KiB/worker 低内存写入、每片 `Sync` + `.fsdownload.meta` 崩溃续传，以及下载完复核 `ETag`/`Size` 防静默拼花。

```go
func pullModelArtifact(ctx context.Context, store fs.FS, remoteKey, localFile string) error {
	info, err := fs.DownloadToFile(ctx, store, remoteKey, localFile,
		fs.WithPartSize(8<<20),        // 8 MiB 一片（下载允许小于 5 MiB）
		fs.WithDownloadConcurrency(6), // 6 并发拉取
		fs.WithResume(true),           // 开启基于 ETag 校验的断点续传
		fs.WithProgress(func(done, total int64) {
			fmt.Printf("\rdownloading %d / %d bytes", done, total)
		}),
	)
	if err != nil {
		return err
	}
	fmt.Printf("\ndone: %s (%d bytes)\n", localFile, info.Size)
	return nil
}
```

---

### 场景 4：浏览器 / 小程序表单直传云存储（限制大小与文件类型）

**痛点**：用户上传头像/视频先传到业务服务器再中转到云存储，白白消耗 2 倍带宽和服务器内存；而只用 `SignPutURL` 又无法在云端强约束最大文件大小和 MIME 类型前缀。

**方案**：后端通过 `fs.AsPostPolicySigner` 生成带约束的 `PostPolicy` 返回给前端；前端按 `multipart/form-data` 直接 POST 到云存储，**且后端不暴露 AK/SK**。

```go
// 后端 API：为前端签发表单直传凭证
func handleUploadPolicy(ctx context.Context, store fs.FS, userID, ext string) (*fs.PostPolicy, error) {
	signer, ok := fs.AsPostPolicySigner(store)
	if !ok {
		return nil, errors.New("当前存储驱动不支持表单直传")
	}
	objectPath := fmt.Sprintf("avatars/%s/%d%s", userID, time.Now().UnixNano(), ext)
	return signer.SignPostPolicy(ctx, objectPath,
		fs.WithExpires(10*time.Minute),
		fs.WithContentLengthRange(1, 5<<20), // 云端强校验：1 B ~ 5 MiB，超限直接 400/403 拒绝
		fs.WithContentTypePrefix("image/"),  // 仅允许 image/* 类型（前端提交真实 Content-Type）
		fs.WithMetadata(fs.Metadata{"uid": userID}),
	)
}
```

前端浏览器收到 `{ url, fields }` 后的提交方式（**切记：`file` 字段必须放在最后**）：

```javascript
const formData = new FormData();
// 1. 先写入后端返回的全部签名字段
for (const [k, v] of Object.entries(policy.fields)) {
  formData.append(k, v);
}
// 2. 使用 WithContentTypePrefix 时，由前端补充真实 Content-Type
formData.append("Content-Type", file.type); // 例如 "image/png"
// 3. 文件字段必须放在最后
formData.append("file", file);

const resp = await fetch(policy.url, { method: "POST", body: formData });
if (!resp.ok) throw new Error(`upload failed: ${resp.status}`);
```

---

### 场景 5：私有文件临时下载链接与 CDN 加速

**痛点**：私有桶里的合同/账单不能公开访问，需要鉴权后给用户发一个 5 分钟有效的下载链接，强制浏览器弹出保存框，并替换为 CDN 域名。

```go
func signDownloadForUser(ctx context.Context, store fs.FS, key, downloadName string) (string, error) {
	signer, ok := fs.AsURLSigner(store)
	if !ok {
		return "", errors.New("当前存储不支持预签名 URL")
	}
	return signer.SignGetURL(ctx, key,
		fs.WithExpires(5*time.Minute),
		fs.WithContentDisposition(fmt.Sprintf(`attachment; filename="%s"`, downloadName)),
		fs.WithCDNDomain("https://cdn.example.com"),
	)
}
```

---

### 场景 6：SaaS 多租户存储隔离

**痛点**：SaaS 平台有几千个租户，不能为每个租户建桶或建独立客户端（耗尽连接池），但又必须保证租户 A 绝对无法通过 `../tenant-b/secret.txt` 越权访问租户 B，且报错信息不能泄漏内部路径前缀。

**方案**：全局只初始化 1 个驱动实例，按请求调用 `fs.Sub(globalStore, "tenants/"+tenantID)`。

```go
func handleTenantRequest(ctx context.Context, globalStore fs.FS, tenantID string) error {
	tenantFS, err := fs.Sub(globalStore, "tenants/"+tenantID)
	if err != nil {
		return err // 自动拦截 .. / \ / NUL 等非法租户 ID
	}
	// Close() 只关闭子视图，绝不影响 globalStore 连接池
	defer tenantFS.Close()

	// 租户只能看到自己的相对路径，底层自动映射到 tenants/<tenantID>/docs/a.pdf
	if err := tenantFS.Put(ctx, "docs/a.pdf", strings.NewReader("...")); err != nil {
		return err
	}

	// 可选能力自动穿透并保持租户作用域隔离（包括 PostPolicy、Tagger、URLSigner 等）
	if signer, ok := fs.AsPostPolicySigner(tenantFS); ok {
		pol, _ := signer.SignPostPolicy(ctx, "uploads/new.png", fs.WithExpires(5*time.Minute))
		// pol.Fields["key"] 自动包含 tenants/<tenantID>/uploads/new.png
		_ = pol
	}
	return nil
}
```

---

### 场景 7：敏感数据透明客户端加密与密钥轮换

**痛点**：金融合同、医疗影像、个人证照存在公有云对象存储时，合规要求**数据出应用前即加密（云厂商也无法解密）**，还要能定期轮换主密钥且不中断读取旧文件、甚至支持 PDF/视频的随机字节读取。

**方案**：纯标准库子包 `github.com/goairix/fs/v2/cryptofs`（分块 AES-256-GCM + 每对象 HKDF 派生密钥 + `KeyRing` 轮换）。

```go
func cryptoVaultDemo(ctx context.Context, rawStore fs.FS, keyV1, keyV2 []byte) error {
	// 密钥轮换期：写入用新密钥 PrimaryID=2，读取自动按 32 字节文件头里的 KeyID 选 1 或 2 解密
	ring := cryptofs.KeyRing{
		PrimaryID: 2,
		Keys: map[uint32][]byte{
			1: keyV1, // 32 字节旧密钥（仅用于解密历史对象）
			2: keyV2, // 32 字节当前主密钥（新写入全部使用它）
		},
	}

	vault, err := cryptofs.Wrap(rawStore, ring)
	if err != nil {
		return err
	}

	// 对业务完全透明：Put 自动流式加密并走底层大文件并发分片上传
	if err := vault.Put(ctx, "contracts/2026-001.pdf", strings.NewReader("confidential")); err != nil {
		return err
	}

	// Stat/List 返回精确明文大小；Copy/Move 走底层服务端拷贝且不破坏可解密性
	_ = vault.Copy(ctx, "contracts/2026-001.pdf", "contracts/2026-001-copy.pdf")

	// 随机读明文范围（自动换算加密块边界并做 AEAD 防篡改/防截断校验）
	rc, err := vault.Get(ctx, "contracts/2026-001-copy.pdf", fs.WithRange(0, 4))
	if err != nil {
		return err
	}
	defer rc.Close()
	part, _ := io.ReadAll(rc)
	fmt.Println(string(part)) // conf
	return nil
}
```

> **安全边界提示**：`cryptofs.Wrap` 故意**不透传** `URLResolver`、`URLSigner`、`PostPolicySigner`（因为云端存的是密文，直接发给浏览器下载也是乱码），请通过业务服务（或搭配 `fs.ToIOFS` + `http.FileServer`）流式解密输出。

---

### 场景 8：冷热数据分层降本与对象标签治理

**痛点**：审计日志、历史备份几乎不读，放在标准存储太贵；临时导出文件希望 7 天后由云端生命周期规则自动删除，不用自己写定时任务扫表。

**方案**：写入时指定 `fs.WithStorageClass`，并用 `fs.AsTagger` 打上生命周期/归属标签。

```go
func archiveAndTag(ctx context.Context, store fs.FS, key string, r io.Reader) error {
	// 1. 直接写入低频/归档存储（跨云自动映射为 STANDARD_IA / IA / WARM 等，也支持透传厂商原生值）
	if err := fs.Upload(ctx, store, key, r,
		fs.WithStorageClass(fs.StorageInfrequentAccess),
		fs.WithContentType("application/gzip"),
	); err != nil {
		return err
	}

	// 2. 打上对象标签，配合云控制台配置规则：ttl=30d 的对象 30 天后自动转归档或删除
	if tagger, ok := fs.AsTagger(store); ok {
		if err := tagger.SetTags(ctx, key, fs.Tags{
			"department": "finance",
			"ttl":        "30d",
		}); err != nil {
			return err
		}
	}
	return nil
}
```

---

### 场景 9：跨云 / 本地到云零落地流式迁移

**痛点**：老系统文件在本地磁盘或阿里云 OSS，需要平滑迁移到 AWS S3 / 华为云 OBS，文件有几个 GB，不想在迁移机磁盘上落临时文件，也不想覆盖目标端已有文件。

```go
func migrateObject(ctx context.Context, srcFS, dstFS fs.FS, key string) error {
	return fs.CopyBetween(ctx, srcFS, key, dstFS, key,
		fs.WithOverwrite(false),                      // 目标已存在则返回 fs.ErrAlreadyExists
		fs.WithPreserveMetadata(true),                // 自动保留 ContentType 与自定义 Metadata
		fs.WithStorageClass(fs.StorageStandard),      // 迁移时顺便调整目标存储类型
		fs.WithPartSize(16<<20),
		fs.WithUploadConcurrency(4),
		fs.WithProgress(func(done, total int64) {
			fmt.Printf("\rmigrating %d / %d\n", done, total)
		}),
	)
}
```

---

### 场景 10：海量目录惰性遍历与批量清理

**痛点**：一个目录下有 50 万个文件，一次性 `List` 全拉进内存会 OOM；找到前 10 个符合条件的文件就想停；清理过期文件逐个 `Delete` 太慢。

```go
func cleanupExpired(ctx context.Context, store fs.FS, dir string, before time.Time) error {
	var batch []string
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if deleter, ok := fs.AsBatchDeleter(store); ok {
			if err := deleter.DeleteBatch(ctx, batch); err != nil {
				return err
			}
		} else {
			for _, p := range batch {
				if err := store.Delete(ctx, p); err != nil {
					return err
				}
			}
		}
		batch = batch[:0]
		return nil
	}

	// IterList 按页惰性拉取；break 会立刻停止后续分页请求
	for entry, err := range fs.IterList(ctx, store, dir, fs.WithRecursive(true)) {
		if err != nil {
			return err
		}
		if !entry.IsDir && entry.ModTime.Before(before) {
			batch = append(batch, entry.Path)
			if len(batch) >= 500 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	return flush()
}
```

---

### 场景 11：对接标准库 `http.FileServer` 实现音视频 HTTP 206 拖动播放

**痛点**：需要通过自己的后端网关鉴权后再输出对象存储（甚至 `cryptofs` 加密后的！）里的 MP4 视频或大 PDF，浏览器拖动进度条会发 `Range: bytes=xxx-yyy`，要求服务端返回 HTTP `206 Partial Content`。

**方案**：`fs.ToIOFS(ctx, store)` 返回的只读文件句柄内置 `io.Seeker`（惰性触发底层 `WithRange`），一行代码直接喂给标准库 `http.FileServer`！

```go
func mediaHandler(store fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 先做业务鉴权...
		// 再把任意 fs.FS（包括 S3 / OSS / local / cryptofs）交给标准库 FileServer
		// 自动支持 Content-Type、Last-Modified、ETag 与 HTTP 206 Range 拖动！
		http.FileServer(http.FS(fs.ToIOFS(r.Context(), store))).ServeHTTP(w, r)
	})
}
```

---

### 场景 12：生产可观测性（OpenTelemetry）与零依赖单元测试

**生产接入 OpenTelemetry（Trace + Prometheus 指标）**：

```go
// 独立子模块：go get github.com/goairix/fs/observability/otel/v2
store := otel.Wrap(rawS3Driver,
	otel.WithDriverName("s3"),
	// 仅 Trace Span 记录路径并支持脱敏；Metric 严格不包含 fs.path，杜绝 Prometheus 高基数爆炸
	otel.WithPathRedactor(func(p string) string {
		return "ext:" + path.Ext(p)
	}),
)
defer store.Close() // 注意：otel.Wrap 的 Close 会转发关闭底层驱动
```

自动采集指标：
- `fs.client.operation.duration`（Histogram，秒）：定位慢请求与 P99 抖动；
- `fs.client.operations`（Counter）：按 `fs.driver` / `fs.op` / `fs.status` / `fs.error_type` 统计 QPS 与错误率；
- `fs.client.bytes`（Counter）：按 `read` / `write` 统计上下行吞吐量。

**零依赖秒级单元测试（`memfs`）**：

```go
func TestOrderExportService(t *testing.T) {
	// memfs 并发安全，完整实现全部对象存储可选能力（含分片、标签、模拟表单直传等），无需 mock 或连云
	store := memfs.New()
	defer store.Close()

	if err := exportCSVToCloud(context.Background(), store, "orders/2026.csv", [][]string{{"id"}, {"1"}}); err != nil {
		t.Fatal(err)
	}
	ok, _ := store.Exists(context.Background(), "orders/2026.csv")
	if !ok {
		t.Fatal("expected exported file to exist")
	}
}
```

---

## 五、常见踩坑与最佳实践（FAQ）

1. **为什么经过 `fs.Sub` / `otel.Wrap` / `cryptofs.Wrap` 包装后，`store.(fs.URLSigner)` 返回 `false`？**
   - 装饰器统一通过委托协议（`XxxProvider`）按需透传能力以避免组合类型爆炸。**所有探测一律使用 `fs.AsURLSigner(store)` 等 `fs.As*` 函数**，永远不要写裸类型断言。

2. **不同装饰器调用 `Close()` 分别会关什么？**
   - 底层驱动（`local`/`s3`/`minio`/`alioss`/`hwobs`/`txcos`/`memfs`）：释放自身资源；
   - **`fs.Sub`**：**只关闭子视图本身**，绝不关闭父 `FS`（适合每次请求创建并 `defer sub.Close()`）；
   - **`otel.Wrap` / `cryptofs.Wrap`**：**会转发关闭底层 `FS`**（持有所有权，只在应用退出时关闭一次）。

3. **为什么不直接传 `io.Pipe` 或无长度流给云驱动 `Put`？**
   - 对象存储 HTTP PUT 要求精确 `Content-Length`。本库已做保护（未知长度流在驱动 `Put` 内部也会自动委托给 `fs.Upload`），但如果你希望控制分片大小、并发度或挂载 `WithProgress`，请直接调用 `fs.Upload`。

4. **`fs.WithStorageClass` 在本地驱动 `driver/local` 上会报错吗？**
   - 不会。本地磁盘没有云端存储类型概念，`driver/local` 会安全忽略该选项，保证同一套业务代码可无痛切换本地与云存储。

5. **`cryptofs` 换了 `WithChunkSize` 后，为什么旧对象 `Stat()` 大小可能偏差几个字节？**
   - 为避免 `Stat`/`List` 额外发起网络请求读 32 字节文件头，`Stat`/`List` 使用当前实例配置的 `ChunkSize`（默认 64 KiB）做 $O(1)$ 数学换算。**生产建议始终保持默认 64 KiB 不变**；即使历史对象用了不同块大小，`Get()` 仍会按对象头部记录的真实 `ChunkSize` 100% 正确解密。

6. **如何统一处理错误？**
   - 一律用 `errors.Is(err, fs.ErrNotFound)`、`errors.Is(err, fs.ErrPermission)`、`errors.Is(err, fs.ErrInvalidPath)`、`errors.Is(err, fs.ErrAlreadyExists)`、`errors.Is(err, fs.ErrInvalidRange)` 判断，无需关心底层是 `os.ErrNotExist` 还是 AWS/OSS/COS/OBS 的不同错误码。
