# Agent Note: 在线说明站点放在独立 page/ 目录并以纯静态文件部署到 Cloudflare Pages

Status: implemented

## Problem

Kiln 需要一个部署在 Cloudflare Pages 上的在线说明站点，用来向外部用户介绍系统组成、配置写法和部署步骤，并统一链接到上游仓库 `https://github.com/hewenyu/kilnflow.dev`。如果直接把说明页放进 `kiln-server`，会让公网访问流量进入原本只面向管理员的控制面；如果再单独建一套 React 或 SSG 前端工程，又会多出一套需要长期维护和升级的依赖。

## Decision

1. **目录与托管隔离**：在仓库根目录新增 `page/`，对外发布的静态文件统一放在 `page/public/`，配合 `page/wrangler.jsonc`（`pages_build_output_dir: "./public"`）和 `page/public/_headers` 安全响应头。`page/README.md` 与 `wrangler.jsonc` 留在 `public/` 外面，不会被公网访问。
2. **不引入前端打包步骤**：直接使用 HTML、CSS 和原生 JavaScript 编写，配色和圆角与 [DESIGN.md](../../../../DESIGN.md) 保持一致，默认输出完整的简体中文 HTML，再通过 `app.js` 提供英文切换和页签交互，方便搜索引擎抓取以及禁用脚本时阅读。
3. **纳入现有文档检查**：把 `page/` 加入 `scripts/governance/docs-ownership.manifest.json`、`scripts/governance/doc-budgets.manifest.json`（`page/README.md` 上限 1200 字）以及 `Makefile` 中 `verify-diff-hygiene.mjs` 的检查范围，统一管理文档字数、路径归属和 JS 注释规则。

## Alternatives considered

- **放进 `kiln-server` 作为未登录首页**：违反 C1（控制面只跑在小 VPS 上）和 C2/C11（控制面面向私有仓库管理员），也会增加控制面需要处理的公网流量和安全边界。
- **在 `page/` 下再建一套 Vite + React + `@primer/react` 或 Astro/Next 工程**：会新增重复的 `package.json`、`pnpm-lock.yaml` 和依赖升级成本；这个说明站点只有页签切换和复制命令等简单交互，不需要前端框架运行时。
- **把 HTML 和 CSS 直接放在 `page/` 根目录**：会导致 `README.md` 和 `wrangler.jsonc` 一起被发布到 Cloudflare Pages 上。

## Consequences

- Cloudflare Pages 可以直接托管 `page/public/`，不需要安装依赖或执行构建命令，也不会增加 `kiln-server` 的程序体积。
- 站点的 Primer 颜色变量需要和 `DESIGN.md` 人工保持同步；所有指向 GitHub 的链接固定使用上游地址 `https://github.com/hewenyu/kilnflow.dev`。
- 修改 `page/` 中的 JS 文件同样会接受 `make lint-docs` 里 `verify-diff-hygiene.mjs` 的检查。
