# Agent Note: CAS 大产物采用预签名同目录分片会话与偏移续传，不用单次整包 PUT 或数据库分片表

Status: implemented

## Problem

Kiln Server 常部署在 Cloudflare Tunnel 或 Cloudflare 反向代理之后（[docs/DEPLOY.md](../../../../docs/DEPLOY.md)）。Cloudflare Free 与 Pro 套餐对单次 HTTP 请求体强制限制 100 MB，超过 100 MB 的单文件产物（如 200–280 MB 的桌面安装包 `.dmg`）在单次整文件 `PUT` 时会被边缘节点直接拦截为 `HTTP 413 Payload Too Large`，导致耗时构建在上传阶段以 `infra.upload` 失败；同时弱网传输中断时无法断点续传，只能从 0 重传整个文件。

## Decision

在 `PrepareUpload` 与预签名 `/cas/{digest}` 端点上采用基于同目录单临时文件的字节偏移分片续传协议（完整现状契约见 [05 [K-CI-STORE]](../../../../docs/spec/05-ci-store.md)）：

- **协议协商与直传兼容**：`PrepareUploadResponse.chunk_size` 下发单片上限（默认 `32 MiB`，客户端上限 `64 MiB`，远低于 Cloudflare 100 MB 限制）。不大于 `chunk_size` 的小对象及 `chunk_size = 0` 的旧版 Server 继续走单次 `PUT` 直传，避免给 manifest 与小文件增加额外往返；新版 Server 同时兼容旧版 Runner 的整包 `PUT`。
- **同目录单文件会话，不建数据库表或边车文件**：每个大文件上传经 `POST` 创建独立 `Upload-ID`（`<size>_<128位随机token>`），在最终对象同一分片目录下建立 `.upload-<sha256hex>-<upload_id>`。文件名直接绑定目标 `digest` 与声明总长，实际已落盘偏移量即文件 `stat` 长度，服务端重启后仍可续传，最终重算完整 `sha256` 通过后即可同目录原子 `rename` 到位。
- **按服务端落盘偏移续传与签名续期**：中断重试前 Runner 先发 `HEAD` 读取服务端真实落盘偏移量（若最后一片已落盘仅响应丢失则直接幂等确认完成），将进度对齐后仅补传剩余字节；跨小时长传遇到预签名 `403` 过期时重新调用 `PrepareUpload` 刷新 URL 并沿用原 `Upload-ID`。校验失败、越界或乱序分片当场删除临时文件，崩溃残留复用 `cas.FSStore.Walk` 与 `retention` 回收。

## Alternatives considered

- **维持单次整包 `PUT`，要求部署方绕开 Cloudflare 或升级企业套餐。** 落选：Cloudflare Tunnel 是公网小 VPS 与家庭构建机接入的常用方式（`C1`），且单次整包传输在公网弱网下仍无断点续传能力。
- **按 `digest` 共用单一临时文件，不建独立 `upload_id` 会话。** 落选：多台 Runner 或超时重连的并发连接写同一 `digest` 时会相互抢占偏移；任一连接写入损坏字节还会污染共享临时文件，导致正常上传方最终 `sha256` 校验失败。
- **经 ConnectRPC 消息流传输二进制分片。** 落选：Protobuf 编解码增加内存拷贝开销，且破坏控制面 RPC 与预签名 HTTP 数据面分离的架构，不利于后续对接外部对象存储预签名地址。
- **在 Postgres 中建分片会话表，或每片落独立文件再拼接。** 落选：独立分片文件完成时需二次全量拷贝拼接、占用双倍磁盘空间与 I/O；新增数据库表引入磁盘与数据库的跨介质状态同步成本，而同目录单临时文件的长度本身就是崩溃一致的唯一偏移真相源。

## Consequences

- 经 Cloudflare Free / Pro 代理接入时，超过 100 MB 直至 `10 GiB` 的产物按 `32 MiB` 分片上传；小文件保持单次 `PUT`。
- 网络断连、网关 `502`/`504` 或最终 `201` 响应丢失时只补传未落盘字节，日志与错误信息全程不暴露预签名参数。
- 非法分片当场清理临时文件，中断放弃的会话在保留期后由 `retention.collect` 自动删除。
