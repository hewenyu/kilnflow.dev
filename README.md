<div align="center">

<a href="https://kilnflow.dev/"><img src="web/public/favicon.svg" width="64" height="64" alt="Kiln 官网" /></a>

# Kiln

**用自己的机器构建、测试和发布 GitHub 私有仓库的代码**

[![License](https://img.shields.io/badge/License-Apache--2.0-blue.svg?style=flat-square)](LICENSE)
[![Latest Release](https://img.shields.io/github/v/release/hewenyu/kilnflow.dev?sort=semver&style=flat-square)](https://github.com/hewenyu/kilnflow.dev/releases/latest)
[![Website](https://img.shields.io/badge/Site-kilnflow.dev-0969da?style=flat-square)](https://kilnflow.dev/)
[![LINUX DO](https://img.shields.io/badge/LINUX%20DO-Community-1C1C1E?style=flat-square&logo=discourse&logoColor=white)](https://linux.do/)

[部署步骤](https://kilnflow.dev/#quickstart) · [配置详解](https://kilnflow.dev/#dogfood) · [控制台预览](https://kilnflow.dev/#console) · [文档目录](https://kilnflow.dev/#docs)

</div>

Kiln 是面向个人和小团队的自托管 CI。你可以在家里的 Mac mini、办公室的 Windows 主机或云上的 Linux 服务器上运行 Runner。Runner 主动连接 `kiln-server`，构建机无需公网 IP。

- 在 `.kiln/workflows/` 里编写 Go、TypeScript 或 C++ 的构建和测试任务。Kiln 把结果回报给 GitHub，在控制台展示依赖图、实时日志和产物。
- 用合并队列按顺序合入通过检查的 PR，按仓库规则自动打 tag。
- 由 Server 统一发布到 GitHub Releases、npm、容器镜像仓库或 HTTP 下载站，发布凭据留在 Server 上。

Kiln 只接入自己账号或组织的私有仓库，跳过所有 fork PR。详见[网络与安全](https://kilnflow.dev/#architecture)。

## 快速开始

1. 准备一个 GitHub 能访问的 HTTPS 地址，按[部署指南](https://kilnflow.dev/#quickstart)创建 GitHub App，用 [Docker Compose](deploy/compose.yml) 启动 Server 和 Postgres。
2. 从 [GitHub Releases](https://github.com/hewenyu/kilnflow.dev/releases/latest) 下载 `kiln` 和 `kiln-runner`，用一次性令牌[注册构建机](docs/DEPLOY.md#51-注册-ci-runner)。
3. 在私有仓库中添加[第一个 workflow](docs/DEPLOY.md#6-第一个-workflow)，推送后在 GitHub 或 Kiln 控制台查看结果。

Kiln 也用自己构建和发布。可以对照[配置详解](https://kilnflow.dev/#dogfood)阅读本仓库的 [CI](.kiln/workflows/ci.yml)、[发布](.kiln/workflows/release.yml)和[合并队列](.kiln/merge.yml)配置。

## 参考文档

| 任务 | 文档 |
|---|---|
| 安装、升级和排查问题 | [部署与使用](docs/DEPLOY.md) |
| 编写构建任务和发布规则 | [Workflow 手册](docs/WORKFLOW.md) · [HTTP 上传协议](docs/UPLOAD-PROTOCOL.md) |
| 了解系统设计 | [架构与安全模型](docs/spec/02-arch.md) · [设计索引](docs/PLAN.md) · [设计决策](docs/decisions.md) |
| 参与开发 | [贡献指南](CONTRIBUTING.md) · [代码地图](AGENTS.md#3-代码地图) · [官网维护](page/README.md) |

## 交流与反馈

欢迎在 [LINUX DO](https://linux.do/) 交流使用经验，在 [GitHub Issues](https://github.com/hewenyu/kilnflow.dev/issues) 报告问题或提出建议。安全漏洞请通过 [GitHub Security Advisory](https://github.com/hewenyu/kilnflow.dev/security/advisories/new) 私下报告。

Kiln 采用 [Apache-2.0](LICENSE) 许可证。
