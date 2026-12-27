<div align="center">

<a href="https://kilnflow.dev/"><img src="web/public/favicon.svg" width="64" height="64" alt="Kiln website" /></a>

# Kiln

**English** · [简体中文](README.zh-CN.md)

**Build, test, and release code from private GitHub repositories on your own machines.**

[![License](https://img.shields.io/badge/License-Apache--2.0-blue.svg?style=flat-square)](LICENSE)
[![Latest release](https://img.shields.io/github/v/release/hewenyu/kilnflow.dev?sort=semver&style=flat-square)](https://github.com/hewenyu/kilnflow.dev/releases/latest)
[![Website](https://img.shields.io/badge/Site-kilnflow.dev-0969da?style=flat-square)](https://kilnflow.dev/)
[![LINUX DO](https://img.shields.io/badge/LINUX%20DO-Community-1C1C1E?style=flat-square&logo=discourse&logoColor=white)](https://linux.do/)

[Setup guide](https://kilnflow.dev/#quickstart) · [Configuration examples](https://kilnflow.dev/#dogfood) · [Dashboard preview](https://kilnflow.dev/#console) · [Documentation](https://kilnflow.dev/#docs)

</div>

Kiln is a self-hosted CI system for individuals and small teams. Run `kiln-runner` on a Mac mini at home, a Windows PC at the office, or a Linux server in the cloud. The runner connects to `kiln-server`, so your build machine doesn't need a public IP address.

- Define build and test jobs for Go, TypeScript, or C++ projects in `.kiln/workflows/`. Kiln reports results to GitHub. The dashboard shows job dependencies, live logs, and build artifacts.
- Use the merge queue to merge pull requests one at a time after they pass checks. Kiln can tag releases automatically based on your repository's rules.
- Publish to GitHub Releases, npm, a container registry, or an HTTP download server. The server handles publishing and keeps the credentials off your runners.

Kiln only runs CI for private repositories owned by you or your organization. It skips all pull requests from forks. See [Networking and security](https://kilnflow.dev/#architecture).

## Quick start

Select **EN** in the website header to read the [setup guide](https://kilnflow.dev/#quickstart) in English.

1. Set up an HTTPS endpoint that GitHub can reach. Create a GitHub App and start `kiln-server` and PostgreSQL with [Docker Compose](deploy/compose.yml).
2. Download `kiln` and `kiln-runner` from [GitHub Releases](https://github.com/hewenyu/kilnflow.dev/releases/latest). Use a one-time token to [register your runner](docs/DEPLOY.md#51-注册-ci-runner).
3. Add [your first workflow](docs/DEPLOY.md#6-第一个-workflow) to a private repository. Push your changes and check the results on GitHub or in the Kiln dashboard.

Kiln builds and releases itself. The [configuration guide](https://kilnflow.dev/#dogfood) walks through this repository's [CI workflow](.kiln/workflows/ci.yml), [release workflow](.kiln/workflows/release.yml), and [merge queue rules](.kiln/merge.yml).

## Documentation

The detailed guides in this repository are in Simplified Chinese.

| Task | Guides |
|---|---|
| Install, upgrade, or troubleshoot Kiln | [Deployment and usage](docs/DEPLOY.md) |
| Define jobs and publishing rules | [Workflow reference](docs/WORKFLOW.md) · [HTTP upload protocol](docs/UPLOAD-PROTOCOL.md) |
| Explore the design | [Architecture and security model](docs/spec/02-arch.md) · [Specification index](docs/PLAN.md) · [Design decisions](docs/decisions.md) |
| Contribute | [Contributing guide](CONTRIBUTING.md) · [Codebase map](AGENTS.md#3-代码地图) · [Website maintenance](page/README.md) |

## Community and feedback

Share your experience on [LINUX DO](https://linux.do/) or [open an issue](https://github.com/hewenyu/kilnflow.dev/issues) to report a bug or suggest a feature. Please [report security vulnerabilities privately](https://github.com/hewenyu/kilnflow.dev/security/advisories/new).

Kiln is licensed under the [Apache License 2.0](LICENSE).
