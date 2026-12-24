# Agent Note: Rust 内置 runtime 按 5 个核心组件组合摘要安装，不下载整包也不做交叉编译

Status: implemented

## Problem

Kiln 需要在 macOS（`host` executor）与 Linux（`host`/`oci` executor）CI Runner 上构建和发布 Rust 仓库，同时满足多版本共存、国内镜像源取包和构建后立即清理编译产物。

Rust 官方发布源（`https://static.rust-lang.org/dist/`）的 standalone 大包（如 `rust-1.84.0-aarch64-apple-darwin.tar.gz`）体积达 346 MB，塞入大量构建不需要的 `rust-docs`、`llvm-tools`、`rust-analyzer`、`rls`，解包数万个 HTML 文档耗时且挤占工具链磁盘上限。此外，Cargo 的 `target/` 编译目录体积极大且不支持并发自校验，如果误配进 `toolcache` 会快速撑爆磁盘。

## Decision

经用户确认更新 `docs/decisions.md` 的 `C7` 与 `C10`（`confirmed_decision: C7, C10`），保持 `C4`（不发 crates.io）和 `C6`（本机配置下载源、强校验 SHA-256）不变：

- **5 核心组件 + 组合 SHA-256**：内置 `rust` importer 从 `channel-rust-<version>.toml` 仅取 `cargo`、`clippy-preview`、`rust-std`、`rustc`、`rustfmt-preview`（1.84.0 `darwin/arm64` 约 160 MB），以 `strip = 2` 经 `os.Root` 安全解包合并为可重定位 sysroot，不执行 `install.sh`、`PostExtract` 清理 `manifest.in` 并核对核心二进制存在。`.kiln/runtimes.lock` 维持单 digest 格式，保存 5 个组件按名排序拼成 `<组件>=<64位小写sha256>\n` 后的规范组合 SHA-256；解析与安装统一校验清单版本、日期与通道身份，先核对清单组合摘要，再逐包流式校验真实 SHA-256，不改 lockfile schema 与 `runner.v1` proto。
- **多版本管理与原生平台**：版本声明按 `rust-toolchain.toml` > `rust-toolchain` > `Cargo.toml`（兼容 `rust-version.workspace = true` 回退 `workspace.package.rust-version`）推导；支持精确版、次版本、`stable`、`beta`/`nightly` 及固定日期通道，锁定为不可变版本（`X.Y.Z`、`beta-YYYY-MM-DD`、`nightly-YYYY-MM-DD`）。只支持 4 个原生宿主平台（`darwin`/`linux` × `arm64`/`amd64`），不做交叉编译。
- **全链路本机镜像源**：`[runtime_sources]` 新增 `rust`、`kiln-runner enroll` 新增 `--rust-source`、`kiln runtime lock` 支持本机源参数；组件下载地址只接受官方前缀、`dist/` 相对路径或当前生效源自身前缀并映射到生效源（拒绝外域地址），兼容标准 `RUSTUP_DIST_SERVER` 镜像；清单身份不符、非法或缺失摘要、外域地址、SHA-256 不匹配与解包失败绝不回退。
- **编译缓存用完即清与容量上限**：`internal/workflow/toolcache.go` 禁止 `CARGO_TARGET_DIR`、`CARGO_BUILD_TARGET_DIR`、`CARGO_BUILD_BUILD_DIR`，编译产物默认留在工作区随 job 结束删除（保留失败现场时除外）；`toolchain.DefaultMaxSize` 由 `5Gi` 提至 `10Gi` 适配多版本 Rust 与 Go / Node / pnpm 共存。

## Alternatives considered

- **直接下载官方 standalone 大包并跳过解包文档。** 落选：虽然单文件 SHA-256 直观，但每次冷装仍要多下载约 185 MB 无用数据，弱网与镜像场景体验差。
- **扩展 `.kiln/runtimes.lock` 与 proto 支持多目标交叉编译 `rust-std-<target>`。** 落选：当前明确不做 Rust 交叉编译，只做宿主原生发布，引入多 target schema 会把复杂度扩散到 Planner、协议与跨平台 linker 维护。
- **允许把 `CARGO_TARGET_DIR` 挂进 `toolcache`。** 落选：Cargo `target/` 不具备并发安全与自校验，跨分支构建易胀破磁盘，违背“每次构建完清理编译缓存”的目标。

## Consequences

- `kiln runtime lock` 仅拉取几百 KB 的 TOML 清单即可锁定 Rust 摘要，无需下载组件包体；不同仓库或分支的多版本 Rust 在 `rt/<digest>/` 共存复用。
- CI Runner 与 `kiln runtime lock` 可按机器切换国内 Rust 镜像源，切换后本地同摘要安装直接复用。
- AI 执行节点（`kiln-orca`）的 `runtime_sources` 透传与 `task exec` 防 `CARGO_TARGET_DIR` 逃逸在后续独立 PR（#30）完成。
