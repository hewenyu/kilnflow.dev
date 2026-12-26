# Agent Note: 清理旧 AI 体系残留表列、单消费者胶水包并补强表归属与词典死键门禁

Status: implemented

## Problem

在卸载 `kiln-orca`、内置 AI 开发子系统并接入云端 AI 审计后，仓库仍遗留多处不再有消费者或写入方的代码、表列与文档：单消费者包（`runnerauth`、`runnerprogress`）和退化的 `opGate` 增加了跳转层；`config_versions`、`jobs.key_parts`、`action_cache.suspect` 等废弃表列仍在迁移与业务 SQL 中占用维护成本；`web/src/i18n/locales/` 残留 36 个旧 AI 开发死键且缺少反向引用校验；`internal/archtest` 的 `TestTablesClassified` 依赖手工维护的 `droppedTables` 清单，后续再新增删表迁移容易漏改。

## Decision

1. **整合单消费者包并移除退化封装**：将 `runnerauth`、`runnerprogress` 合入唯一消费者 `internal/server/ci/runnerapi`，内联 `opGate`，收敛 9 个升级状态常量到 `internal/upgrade`，精简 `gitcred` 与 `upgradectl` 仅面向 CI Runner 的参数，并保留 C23 `mergequeue.DevOwner` / `DevConflicts` 预留接口。
2. **追加式迁移清理废弃表列（`migrations/0052_drop_dead_schema.sql`）**：删除 `config_versions` 表与 `jobs.{config_version,parent_job_id,key_parts}`、`environments.sync_github_deployments`、`runs.workflow_blob_sha`、`attempts.cpu_seconds`（保留 `proto/kiln/runner/v1/runner.proto` 中已发布的 `cpu_seconds = 7`）、`action_cache.suspect`、`auto_tags.head_ref`、`auto_tag_candidates.head_ref`、`events.{installation_id,source}`、`outbox.installation_id`、`ai_review_runs.warnings`、`ai_cloud_oauth_grants.last_used_at`；同步移除对应读写逻辑与死代码（保留仍有调用方的 `toolchain.InstallSummary` 并迁入 `sources.go`）。
3. **补强两道机械门禁**：
   - `internal/archtest/archtest_test.go` 的 `TestTablesClassified` 改为按迁移文件顺序重放 `CREATE TABLE` / `DROP TABLE`（由 `TestApplyTableDDL` 自测），不再手工维护 `droppedTables`。
   - `internal/server/web/text_test.go` 新增词典反向死键与未使用 `msgID` 检查，扫描 `web/src` 非测试源码（识别 `enumLabel` 与模板前缀动态引用）及服务端 `messages` 注册表；负向验证确认精确命中 36 个旧 AI 开发死键后，从 `zh-CN.json` 与 `en.json` 同步删除。
4. **轮询 SQL 瘦身与文档同步**：`job_detail.go` 复用 `p.Jobs` 中已查出的 `jobView`，`overview.go` 合并去重多个列表后单次调用 `d.runViews`，`settings_repos.tsx` 移除无条件 5 秒轮询；全部规格、手册与治理配置按现状口径对齐。

## Alternatives considered

- **直接改写历史迁移文件**：会破坏已运行实例的迁移校验语义，违背追加式迁移约定；改用新增 `0052_drop_dead_schema.sql` 并保留历史迁移只增不改。
- **继续保留 `droppedTables` 手工白名单**：每次删表都要在 SQL 与 Go 测试两处同步，改用 DDL 顺序重放后只剩唯一真相源 `migrations/*.sql`。
- **仅靠人工检索或在前端 vitest 中跨目录扫描清理 i18n 死键**：人工检索容易反复堆积孤立词典项；而 `ci.yml` 与 `release.yml` 的 `web` job 声明了 `inputs: [web/]`（未列出的服务端目录在容器工作区不可见，扩宽 `inputs` 又会让后端改动击穿前端测试缓存），因此将跨前后端的反向死键检查放在已有全仓输入的 `internal/server/web/text_test.go` 中。

## Consequences

- 数据库表归属检查直接随 `migrations/*.sql` 演进，`config_versions` 与废弃列彻底退出运行时与 schema；前端词典保持零死键，两个语言文件同步缩减至 1667 条。
- `job_detail` 与总览页轮询查询次数下降，`settings_repos` 不再空转拉取；ESLint 白名单与治理配置不再引用已删除的 `kiln-orca`。
- `runner.proto` 字段编号与 `C1–C23` 既定决定保持不变，`internal/server/ci/engine` 与 `internal/server/ai` 的领域隔离继续由 `internal/archtest` 强制保障。
