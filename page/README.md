# Kiln 在线说明站点（Cloudflare Pages）

本目录存放 [kilnflow.dev](https://kilnflow.dev/) 的静态文件。使用 Kiln 请查看[配置详解](https://kilnflow.dev/#dogfood)和[部署步骤](https://kilnflow.dev/#quickstart)。站点使用 HTML、CSS 和原生 JavaScript，无需安装依赖或打包。

## 目录结构

| 路径 | 用途 |
|---|---|
| `wrangler.jsonc` | Wrangler Pages 配置文件，指定静态输出目录为 `./public` |
| `public/index.html` | 站点首页（默认输出简体中文静态 HTML，支持切换到英文） |
| `public/styles.css` | 浅色/深色主题变量与响应式布局样式，颜色和圆角规则与 [DESIGN.md](../DESIGN.md) 保持一致 |
| `public/app.js` | 语言切换、主题切换、流水线执行过程切换、控制台示例页签、配置示例切换和复制命令功能 |
| `public/favicon.svg` | 网站图标，与控制台 `KilnMark` 保持一致 |
| `public/og-cover.svg` | 社交链接分享时显示的封面图（1200×630） |
| `public/_headers` | Cloudflare Pages 安全响应头与静态文件缓存设置 |

## 编写与链接约定

- **视觉统一**：复用 [DESIGN.md](../DESIGN.md) 的 GitHub Primer 配色变量、6px 圆角、1px 边线、系统与中文字体、`tabular-nums` 以及固定深色（`#0d1117`）日志区域；不引入其他前端框架或外部字体。
- **内容真实**：遵循 [PRODUCT.md](../PRODUCT.md)，不编造用户评价、使用方徽标或性能测试数字；页面中的流水线过程与 `.kiln/` 示例均来自本仓库实际配置。
- **上游仓库地址**：页面里所有 GitHub 链接固定指向 `https://github.com/hewenyu/kilnflow.dev`，确保从分支或 fork 合并回上游后链接依然正确。

## 本地预览

不需要安装 Node.js 依赖，用 Python 自带的静态服务器即可在本地查看 `page/public/`：

```bash
python3 -m http.server 4173 --bind 127.0.0.1 --directory page/public
```

如果本机已经安装了 Wrangler，也可以用它启动本地预览并验证 `_headers` 响应头：

```bash
npx wrangler pages dev page/public
```

## 部署到 Cloudflare Pages

### 方式一：连接 Git 仓库（推荐）

在 Cloudflare Dashboard 中依次进入 **Workers & Pages** → **Create** → **Pages**，连接本仓库后按下面三项填写：

| 配置项 | 填写值 |
|---|---|
| Root directory | `page` |
| Build command | 留空 |
| Build output directory | `public` |

部署完成后，在 **Custom domains** 中绑定 `kilnflow.dev`（或你自己的域名）。把网页文件放在 `public/` 子目录下，可以避免 `page/README.md` 和 `page/wrangler.jsonc` 被当作网页文件公开访问。

### 方式二：使用 Wrangler CLI 手动部署

```bash
cd page
npx wrangler pages deploy --project-name kilnflow
```

Wrangler 会读取 `wrangler.jsonc` 里的 `pages_build_output_dir` 配置，只上传 `./public` 目录。

## 安全响应头与缓存设置

`page/public/_headers` 为全站返回 `X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: strict-origin-when-cross-origin` 和最小化 `Permissions-Policy`，同时为 `.svg`、`.css`、`.js` 设置 `Cache-Control: public, max-age=3600, must-revalidate`。
