# Agent Note: 控制面公网边界加固、单实例启动锁与对账清理可靠性

Status: implemented

## Problem

`kiln-server` 直接暴露在公网 VPS，并按单实例模型运行，但此前存在多处公网 DoS、凭据落盘与可靠性缺口：

1. 未防止运维误启双实例，两个进程并发执行 `ExtendLeasesOnStartup`、`publish.ResetClaims`、共享本地 `KILN_DATA_DIR` 或抢占后台循环会破坏单实例不变量。
2. `POST /webhook` 允许 32 路并发把最大 25 MiB 的未认证请求体全量读入内存后再验签，易触发公网内存放大攻击。
3. Connect RPC 仅在 interceptor 中鉴权且统一放宽到 16 MiB，未认证请求可先消耗解码与内存，且缺少非 CAS 路由的请求体读超时。
4. `auth` 签名密钥明文存入 `kv`；OIDC 公网发现与 JWKS 端点无缓存无限流；`SetSecret` 服务端未校验 1 MiB 上限。
5. `autoscale` 孤儿对账吞错仍推进周期；`retention` 提交 `purged_at` 后若进程崩溃会留下永久孤儿日志文件。

## Decision

统一在控制面边界与关键后台循环实施纵深加固，不新增数据库迁移：

- **单实例启动锁**：`Server.Run` 最前面在独立连接上抢占 Postgres 会话级 advisory lock（`kiln:server-singleton`），冲突即 fail-fast 退出，待 HTTP 停止且全部后台循环退出后在 `defer` 释放。
- **Webhook 流式验签与溢写**：并发读体上限降至 8；通过 `io.TeeReader` 边读边算 HMAC-SHA256，前 1 MiB 留内存、超出部分溢写临时文件，恒定时间验签失败直接 401 关连接并清理临时文件，绝不把未认证大包读回内存。
- **RPC 解码前鉴权与读体超时**：`AdminService`（2 MiB）与 `RunnerService`（5 MiB）使用 `connect.WithRequestGate` 在解码前校验凭据；`Enroll`/`Authenticate` 免 Bearer 但通过 Gate `Content-Length` 检查与 `MaxBytesReader` 双重限制 64 KiB。在 `newHTTPServer` 外层为非 `/cas/` 的 POST/PUT 设 30s 读体 deadline，请求体读完立即清零，兼顾慢体防护、`Acquire` 25s 长轮询与 10 GiB CAS 上传。
- **密钥与公网接口保护**：`auth.Load` 用 `secretbox`（`enc:v1:`）加密存储密钥，遇旧明文保留原字节并 CAS 就地升级；OIDC 公网端点加 30s 内存缓存（带 generation 计数与写库主动失效）及令牌桶限流（429）；`admin.Service.SetSecret` 服务端强制 `MaxSecretValueBytes = 1 << 20`。
- **对账与清理可靠性**：`autoscale` 孤儿对账用 `errors.Join` 聚合错误，仅全成功才 `markOrphanDone()`；`retention` 保持 `purged_at` 先提交顺序，新增 `sweepOrphanLogs` 补偿清理早于 `cutoff` 且对应 run 已清理或不存在的孤儿日志。

## Alternatives considered

- **使用本地文件锁防双实例**：只能保护同机同目录，无法拦截跨容器或跨主机误连同一 Postgres 的双实例；Postgres 会话级 advisory lock 在进程崩溃时由连接断开自动释放，无僵尸锁问题。
- **设置全局 `http.Server.ReadTimeout`**：会直接切断 10 GiB `/cas/` 分片上传并干扰长连接，因此采用路由级 `ResponseController.SetReadDeadline` 且显式排除 `/cas/`。
- **直接废弃 `kv` 明文密钥强制轮换**：升级会导致所有在线 Runner token、Dashboard 会话与在途 CAS 预签名 URL 瞬间失效，故保留原字节并原子升级为密文。

## Consequences

- 双实例误启在触碰租约与发布认领前即被拦截；公网未认证大包与慢体攻击的内存与连接池放大风险受控。
- `Server.Handler()` 保持 `archtest` AST 白名单结构不变，无需修改治理脚本或迁移文件。
- 历史部署升级到密文密钥与 OIDC 缓存零停机兼容，唯一前提是已按规范配置 32 字节 `KILN_MASTER_KEY`。
