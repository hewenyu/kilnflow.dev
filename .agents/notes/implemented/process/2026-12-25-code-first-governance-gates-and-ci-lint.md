# Agent Note: 升级 dsh-osc 代码级治理门禁并补齐 CI lint 与前端内嵌构建

Status: implemented

## Problem

Kiln 此前接入了旧版 `hewenyu/dsh-osc`（`8b71c9fb`），缺少治理树结构校验、脚本版本漂移检查、diff 注释与抑制卫生门禁以及对抗审查引用核验脚本。全仓存在 55 处装饰性分节横幅注释和 2 处行内 `eslint-disable` 注释（以及 `ratchet.baseline.json` 存量），`internal/archtest` 的 `listPackages` 只按本机单一平台扫描导致跨平台构建标签文件漏检，`docs-ownership.manifest.json` 漏映射 `internal/db`、`internal/pgtest` 与基础工具库，`.kiln/workflows/ci.yml` 的 `test` job 漏跑 `make lint-go`，`build` job 未拉取 `web.dist` 导致 CI 编译产物内嵌空前端，多处源码注释仍提及已卸载的 `kiln-orca` / AI 执行节点。

## Decision

1. **同步 `hewenyu/dsh-osc` 至 `33737ad4`**：更新 `.claude/skills/` 与 `.agents/skills/` 中的四个 skill（`sustainable-engineering`、`doc-stewardship`、`unslop`、`adversarial-review`）并更新 `skills-lock.json`；使用 `sync-governance.mjs --apply --all` 将全部 9 个零依赖治理脚本同步到 `scripts/governance/`。
2. **清零注释横幅、行内 ESLint 抑制与棘轮存量**：移除 26 个 Go 文件中的 55 处分节横幅注释；在 `web/eslint.config.js` 对 `src/pages/job/log.ts` 窄范围声明 `no-control-regex: 'off'`，删去两行 `eslint-disable-next-line`，并用 `ratchet-baseline.mjs --prune` 清零存量（不修改既有规则的 `fingerprint` 定义以通过 `--base` 单调性门禁）；清理已卸载系统的过时注释。
3. **补强 CI 与跨平台边界门禁**：在 `Makefile` 的 `lint-docs` 接入 `verify-governance-tree.mjs --append-only migrations`、`sync-governance.mjs --check`（同时校验 `.claude/skills` 与 `.agents/skills`）和基于 `find` 的 `verify-diff-hygiene.mjs --files`（兼容无 `.git` 的 CI 容器）；增强 `internal/archtest` 遍历四个发布平台合并依赖图与 Go 文件；补全 `docs-ownership.manifest.json`；在 `.kiln/workflows/ci.yml` 补跑 `make lint-go`、`inputs` 纳入 `.kiln/runtimes.lock`（同步 `release.yml`），并让 `build` job `needs: [web]` 与 `fetch: web.dist`。

## Alternatives considered

- **仅在 CI 中用 `verify-diff-hygiene.mjs --base origin/master`**：Kiln 自托管 CI 容器不保留 `.git` 目录，因此 `Makefile` 使用 `--files` 配合 `find` 扫描业务目录，全量清零存量后在有无 `.git` 环境下行为一致；本地评审时仍可使用 `--base`。
- **继续保留 `web/src/pages/job/log.ts` 的行内 `eslint-disable` 并在棘轮中豁免**：`ratchet.config.json` 已要求优先在配置文件中窄范围声明规则，迁移到 `web/eslint.config.js` 后棘轮存量归零且 `verify-diff-hygiene` 零例外通过。
- **只在 `ci.yml` 中跑 `go mod tidy -diff` 和 `make test-go`**：无法拦截四平台交叉编译阶段的 `golangci-lint` 问题，导致 `auto: true` 自动合入漏检；补跑 `make lint-go` 使 CI 与 `.kiln/agent/review.md` 必做清单一致。

## Consequences

- `make lint-docs` 覆盖全部 9 个治理脚本中的 8 个自动门禁（`verify-review-proof.mjs` 供评审与对抗核查使用）：在含 `.git` 且存在 `origin/master` 的本地工作区自动为 `verify-doc-budgets.mjs`、`verify-governance-tree.mjs` 和 `ratchet-baseline.mjs` 传入 `--base origin/master` 启用防退化检查（拦截抬高文档预算、修改历史迁移与放松棘轮基线）；在无 `.git` 的断网 CI 沙箱中自动回退为全量静态校验，对新增横幅注释、无说明抑制、治理脚本漂移和历史迁移序号冲突即时报错。
- `internal/archtest` 对 `darwin/linux × arm64/amd64` 全部文件生效，`ci.yml` 真实执行 `make lint-go` 并构建含真实前端产物的 `kiln-server`。
- `scripts/governance/ratchet.baseline.json` 中 `no-new-eslint-disable` 存量归零。
