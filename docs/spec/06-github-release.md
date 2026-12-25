# 06 [K-GH-REL] GitHub 集成、多目标发布、合并队列与自动打 tag

* **关联红线**：Git `AGENTS.md` C2–C5、C12、C17–C19；D8、D12
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[03 [K-CI-WF]](03-ci-workflow.md)、[04 [K-CI-EXEC]](04-ci-exec.md)、[07 [K-AI-CORE]](07-ai-core.md)
* **旧章节映射**：`PLAN §7.2–7.3`、`§13.1–13.9`、`§20.4`、`§21.1`、`§28`、`§29`
* **版本伴生契约**：HTTP 上传协议 v1 见 Git `docs/UPLOAD-PROTOCOL.md`；部署/CLI 操作见 Git `docs/DEPLOY.md`。

> **导读与核心不变量**： 本页涵盖 Kiln 控制面与外部世界（GitHub、npm、OCI Registry、HTTP 上传）的全部入站事件与出站写操作。
>
> 1. **先打 tag 再发布**：只有 `tag push` 触发发布；四类发布目标（GitHub Release、npm、镜像、HTTP 上传）全部由 Server 两阶段提交，已发布版本不可覆盖。
> 2. **单仓库单一执行者（C17–C19）**：合并队列与自动打 tag 各持仓库级 advisory lock，每次按最新状态重新判定；无幂等键外部写（评论、关闭 issue）先写意图、最多尝试一次。
> 3. **PR 无法绕过审计**：`.kiln/merge.yml` 与审计说明一律从默认分支 / PR `base` 读取；`auto: true` 必须要求 `required` 含 `ai-review`。


---

## 1. GitHub App 集成、事件接入与对账（原 §7.2–7.3、§13.1–13.3、§13.5）

### 1.1 App 权限与事件过滤

* **权限**：Contents RW、Checks RW、Issues RW、Metadata R、Pull requests RW；安装范围 `Only on this account`。使用 Rulesets 保护 tag 的仓库须将 App 加入 bypass 列表。
* **Token 分级**：App JWT（9 分钟缓存）→ Installation token（按 installation 缓存，过期前 5 分钟刷新）；CI Runner 所需的 git token 由 Server **按操作单独签发、单仓库窄权限、用后吊销**（见 [04 [K-CI-EXEC]](04-ci-exec.md)）。
* **Ingest 流水线**：HMAC 验签 → `events` 按 `delivery_id` 去重 → 202 立即响应 → 后台异步三道过滤（账号白名单 + 授权仓库定向校验 + 本 App 推送的 tag 仅更新 `ref_heads`；本 App 分支 push 与 PR 事件照常处理）。
* **过时事件判定**：按 `events.received_at` 顺序判定；已有同一 PR 状态变化或同一 ref 更新 `after` 的较新事件时，旧事件按过时忽略；连续未规划成功的分支 push 向前合并 `before` 范围用于 `paths` 匹配（最多回溯 100 条）。
* **对账（C12）**：默认不做周期对账；支持显式补对账（Dashboard / `kiln repo reconcile`），首次对账只记基线不触发构建（防误发布历史 tag）；可选开启周期对账（须同时设 `KILN_RECONCILE_INTERVAL` 与 `KILN_RECONCILE_REPOS`，限流剩余低于 20% 自动跳过）。
* **fork PR**。每次触发检查的 webhook、对账、按 PR 手动审计和重跑均复查[作者写权限](02-arch.md#51-信任边界四道防线)。拒绝时记录事件结果或返回跳过原因，保留上次处理的 `ref_heads`。权限查询异常时 webhook 走事件重试，对账等下一轮，限流沿用 installation 冷却。撤权阻止新任务，已授权任务仍绑定原 SHA。关闭和转草稿照常执行取消逻辑。

### 1.2 Check Run 与速率预算

* **命名与不可变** **`external_id`**：
  * CI 汇总：`<workflow> (<event>)` → `run:<run_id>:<rerun>`；CI job：`<workflow> / <job 显示名> (<event>)` → `job:<job_id>`；
  * AI 审计汇总：`ai-review (<event>)` → `ai-request:<id>`；AI 任务：`ai-review / <agent · 平台> (<event>)` → `ai-task:<id>`。
* **幂等创建**：创建前按名称列出该 commit 上本 App 的 Check Run，匹配 `external_id` 复用，防崩溃重创；失败/超时附最后 50 行日志；被 `paths` 排除仍建 `skipped` 汇总 Check Run。
* **速率保护**：outbox 同对象合并；限流按 installation 暂停至 `Retry-After` / `X-RateLimit-Reset + 1s`，推迟不计重试次数。


---

## 2. 两阶段多目标发布（原 §13.4、§13.6–13.9、§21.1）

发布 job（`release:`，无 steps）永不缓存，由 Server 唯一 publisher 串行执行（先续做中断项），仅允许 `tag push` 触发且须声明已存在的 `environment`。

### 2.1 三阶段流水线（0 准备 → A 暂存 → B 提交）

1. **阶段 0（准备）**：读 CAS 上游输出，确定性打包 `release.assets`（路径排序、mtime 为 tag commit 时间、uid/gid 0、权限 0755/0644）与 `SHA256SUMS`；打包 npm tarball；校验 OCI layout。
2. **阶段 A（暂存，任一失败全停、对外不可见）**：
   * 复核源 tag 仍指向当前 commit；复核 environment ref 策略后解密凭据；
   * **已发布版本不可变检验**：各目标比对既有版本内容（GitHub 比 asset 大小与 digest，npm 比 `dist.integrity`，镜像比不可变 tag digest，HTTP 上传比清单）——一致则幂等跳过，不同则阶段 A 直接失败，绝不覆盖；
   * **私有 → 公开防泄露检查**：源私有、目标公开（公开 GitHub 仓或公开 npm）时，逐字节不区分大小写扫描 asset 名、归档路径/正文、Release notes 与 `package.json`，命中源仓库 `owner/name` 即失败（除非显式 `allow-source-name: true`）；
   * 分别暂存：推送镜像 blob/manifest（不打 tag）、建/复用带 `<!-- kiln-run:<run_id> -->` 的 GitHub draft Release 并上传 asset、HTTP 上传 `PUT` 暂存。
3. **阶段 B（按序不可取消提交）**：`npm publish`（最先，因不可删除）→ 镜像不可变 tag 与浮动 tag → HTTP `POST publish` → GitHub draft 转正式发布（`notes.from: draft` 跳过）。失败后重跑整个发布 job 幂等续做。

### 2.2 四类发布目标要点

* **GitHub Release（含跨仓库发布 §13.6）**：目标仓库须同账号同 installation 且在 environment `publish-to` 白名单内；跨仓库须显式指定 `notes.from`（`<文件路径>` / `draft` / `github`），目标仓库无同名 tag 时由 GitHub 按 `target` 分支 HEAD 创建。
* **npm（§13.7）**：registry/scope/token 按账号配置（`kiln npm set`，信封加密只写不读），workflow 仅写短名，自动发布为 `@<scope>/<name>`；支持原样 `.tgz` 或由 Kiln 确定性打包；`private` 为真值拒绝发布；`dist-tag: auto` 按 semver 选 `next`/`latest`/`latest-<major>`。
* **容器镜像（§13.8）**：当前通过 `buildkit: true`（仅限开启 `buildkit` 的 Runner，独立特权 daemon 仅暴露 job 专用 volume unix socket，公开基础镜像）产出 OCI layout，Server 合并多架构 index 推送；推荐账号级 `docker-release` environment 集中存凭据；`floating-tags` 仅当本版为最高正式版本时移动。
* **HTTP 上传（§13.9）**：协议 v1（`GET` 查 / `PUT` 暂存 / `POST` 原子提交）见 Git `docs/UPLOAD-PROTOCOL.md`，token 须引用 secret。
* **Kiln 自举发布（§21.1）**：`.kiln/workflows/ci.yml`、`release.yml`（二进制 + `@yuebanlaosiji/kilnflow-runner-*` + `@yuebanlaosiji/kilnflow-orca`）与 `docker.yml`（`hewenyulucky/kilnflow`）互相独立；测试镜像推 `v*-docker-test*` 走 `publish-test` 不碰 `latest` 与 Release。


---

## 3. 合并队列（原 §28，C17）

仅依赖平台接口 `forge.Repo`（不依赖 GitHub 分支保护），每个仓库单一执行者持 session advisory lock（`kiln:mergequeue:<repo_id>`），每步经纯函数 `decide(snapshot)` 判定（单轮最多 20 步），5 分钟兜底扫描非空仓库。

### 3.1 入队、多目标分支队列与冲突交回（C23）

* **允许合并的目标分支（`branches`）**：`.kiln/merge.yml` 可选配置精确短分支名列表 `branches`（省略默认 `[<仓库默认分支>]`，拒绝通配符/空白/重复/显式空数组）。队列按平台最新 `pull.BaseRef` 分组，每条目标分支拥有独立队首与 `maxSteps` 推进预算；`action_base` 与 `UpdatedFrom` 严格按目标分支隔离，防止 PR 改投目标分支后误接受旧更新提交或误沿用审计；`.kiln/merge.yml` 有配置错误时一律等待不误出队。
* **入队**仅限同仓 PR。规划完成时记录 `pr_plans`，仅对同仓 PR 在同一事务中提名自动入队。通过 `kiln:merge`、Dashboard/CLI 或 `auto: true` 入队，按目标分支分组、按入队先后处理各分支队首。
* **核心检查序**：已合并 → 继续未完出队 → 已关闭/无 label → fork/非允许目标分支/draft → head 变化（非队列更新或目标分支改投则出队/重置）→ 更新分支等待（10m 重试、3 次超时出队）→ `.kiln/merge.yml` 有效 → `pr_plans` 规划完成 → 无失败/取消验证 → 非空验证且满足 `required` → 落后则 `UpdateBranch` → 不落后则带 `expected_head_sha` 合并。
* **合并冲突按归属分流（I15、I17、I18）**：平台报冲突且复读确认 `mergeable=false && mergeable_state=dirty` 时，仅按 Server 记录的工作项与 PR 归属（且目标分支匹配 `DevOwner.BaseRef`）判断：
  * 属于活跃 AI 开发工作项 → **同事务**出队（`removal=conflict_dev`）并交回工作项启动冲突返修；
  * 已结束工作项、目标分支改变或第三方 PR → 出队（`removal=conflict_author`）并评论请作者处理。
* **队列更新分支后审计沿用**：队列更新分支产生的 merge commit（父提交为 `(旧 head X, base)`）在规划新 AI 审计请求时，若本 App 触发、PR 在队中、旧 head X 的 AI 审计请求已成功、任务平台集合（含 `any_of` 组）一致且新旧 `policy_digest` 相同，则直接沿用旧 AI 审计结论（不占 AI 节点、不重发 PR review），CI 照常重跑。

### 3.2 关闭关联 Issue 与 C19 至多一次（§29.8）

* App 合并 PR 不会自动触发 GitHub `Closes #N`，由队列执行者在请求合并时经 GraphQL `closingIssuesReferences` 一次性冻结当时仍打开的同仓关联 Issue（最多 50 个），合并后逐个留言并关闭（24 小时放弃）。
* **无幂等键写操作铁律（C19）**：出队评论（`comment_state=attempted`）、关闭 Issue 的留言与关闭（`pending → commenting → closing → closed`）在调用前落盘意图；明确未生效（4xx/限流）清标重试；**结果不明（网络/超时/5xx，`forge.Uncertain`）绝不重试**，只读核对状态或标 `unknown` 交人。


---

## 4. 自动打 tag 与自动入队（原 §29，C18）

配置在默认分支的 `.kiln/merge.yml`（`method`、`branches`、`required`、`auto`、`tag: {prefix, initial, branch}`）；PR 合并时刻的 label 控制版本递增（`release:major` > `release:minor` > 默认 patch；`release:skip` 最高优先跳过；`kiln:hold` 阻止自动入队）。

* **自动打 tag 不变量（T1–T4）**：
  * `T1`：每个 `(repo_id, sha)` 至多一个版本 tag，每个版本号至多一个 commit；
  * `T2`：每个打出的 tag 恰好规划一次 push 发布；
  * `T3`：版本顺序严格单调且已有最大版本 tag 所在 commit 必为本次祖先（防晚到旧 commit 抢高版本号）；`tag.branch` 为唯一发版分支（省略默认仓库默认分支，允许独立于 `branches`，如 `branches: [dev]` + `tag.branch: master`），同 SHA 在多分支合并时通过 `auto_tag_candidates`（迁移 `0044`）在 `auto_tags` 行锁下支持 fast-forward 晋级；
  * `T4`：仅由 PR 合并入发版分支触发；第三方 Bot 合并且作者为 Bot 时不打，但**具有 Server 可信 AI 开发工作项永久归属（`dev_pull_origins`** **/** **`dev_pull_origin_checks`，迁移** **`0043`）的非设计 Kiln AI 开发 PR** 允许正常触发自动打 tag 与发布（继续严格拦截第三方 Bot、伪造分支与设计 PR）。
* **状态推进**：持仓库锁 `kiln:autotag:<repo_id>` 串行执行 `pending → tagging（先落 tag 名意图再建 ref）→ tagged →（释放锁后）planned`，崩溃重试按名称查 tag 幂等收敛。
* **自动入队**：开启 `auto: true`（`required` 须含 `ai-review`）时，验证通过、未挂 `kiln:hold` 且未处于 `hold_pending`、该 head 未被移出队列（冲突交回 AI 开发后生成的新 merge head 除外）时，先加 `kiln:merge` 再入队。
* **审计防自放行（§29.6）**：PR 审计说明路径与内容一律从 PR `base` commit 读取，并计算 `policy_digest`；默认分支改动审计规则后，队列更新分支不再沿用旧审计。
