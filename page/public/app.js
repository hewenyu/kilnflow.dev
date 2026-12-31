const UPSTREAM_BASE = 'https://github.com/hewenyu/kilnflow.dev';
const STORAGE_LOCALE_KEY = 'kiln-page-locale';
const STORAGE_THEME_KEY = 'kiln-page-theme';

const I18N = {
  'zh-CN': {
    skipLink: '跳转到正文',
    navAria: '主导航',
    navFeatures: '系统组成',
    navConsole: '控制台说明',
    navArch: '网络与安全',
    navDogfood: '配置详解',
    navQuickstart: '部署步骤',
    navDocs: '文档目录',
    headerStart: '开始部署',
    heroEyebrowTag: '系统说明与部署指南',
    heroTitle: '在自有机器上构建、合并并发布私有仓库的自托管 CI',
    heroLead:
      'Kiln 用于替代 GitHub Actions 自托管 Runner，支持 Go、TypeScript 与 C++ 私有仓库。整套系统包含运行在公网主机上的控制面（kiln-server 与 Postgres 数据库）、支持 macOS、Linux 与 Windows 的构建服务（kiln-runner），以及日常管理用的命令行工具（kiln）。构建任务在你的机器上执行并写回 GitHub Check Run，版本发布与合并队列由服务端统一完成。',
    heroCtaPrimary: '按步骤部署',
    heroCtaSecondary: '查看 GitHub 仓库',
    heroCtaRelease: '下载程序包',
    copy: '复制',
    copied: '已复制',
    fact1Val: '3 个程序',
    fact1: '服务端、Runner、CLI',
    fact2Val: '0 入站端口',
    fact2: 'Runner 主动连接',
    fact3Val: '4 类发布目标',
    fact3: 'Release / npm / 镜像 / HTTP',
    fact4Val: '12h / 30d',
    fact4: '日志清理 / 工具复用',
    pipelineAria: 'Kiln 仓库流水线执行过程示例',
    pipelineBadge: '仓库运行实例',
    pipelineHint: '点击下方任意任务节点，查看该阶段的具体执行过程',
    pipelineTablistAria: '流水线 Job 节点',
    stagePlan: '第 1 阶段 · 前端与检查',
    stageVerify: '第 2 阶段 · 测试与编译',
    stagePublish: '第 3 阶段 · 服务端发版',
    jobWebMeta: '命中缓存时直接复用',
    jobGovMeta: '执行 8 项文档检查',
    jobTestMeta: 'Postgres 容器跑测试',
    jobBuildMeta: '编译三个可执行程序',
    jobPubMeta: '发布 Release 与 npm',
    jobDockerMeta: '推送多架构镜像',
    featKicker: '第 1 节 · 系统组成与工作方式',
    featTitle: 'Kiln 的六个核心工作机制',
    featDesc:
      '下面按实际运行顺序列出 Kiln 在机器接入、缓存复用、版本发布、合并队列、工具安装与日常存储上的处理方式。各条规则的编号对应仓库中的 docs/decisions.md。',
    f1Title: 'Runner 主动连接服务端，支持 macOS、Linux 与 Windows',
    f1Body:
      '闲置的 Mac mini、Linux 主机、Windows 主机或云主机都可作为构建机。注册时使用一次性令牌生成本机 ed25519 密钥对，之后由 Runner 主动向服务端发起出站长轮询连接，不需要公网 IP 或在防火墙开放入站端口。',
    f2Title: '按输入摘要复用缓存，相同内容不重复执行',
    f2Body:
      '服务端在规划阶段通过 Git Trees API 计算显式声明的 inputs 目录、上游产物摘要与 runtimes.lock 的哈希值。若缓存中已有相同哈希的成功记录，任务直接复用已有结果；同时触发的相同任务会自动合并等待同一份执行结果。',
    f2Tag: '同 key 合并',
    f3Title: '版本发布由服务端统一执行，构建机不接触密钥',
    f3Body:
      '推送 v* 标签后，构建机只负责编译并上传产物。打包校验和文件以及向 GitHub Release、npm、镜像仓库和 HTTP 下载站提交发布的操作全部由 kiln-server 完成，发布凭据不会下发到构建机；使用 archive: none 时会保留 .tar.xz、.dSYM.tar.gz、.so.1.2.3 等复合与版本化后缀，也不会重复追加 .exe。',
    f4Title: '内置串行合并队列，合入后可自动打版本 tag',
    f4Body:
      '每个仓库由单一执行者通过 Postgres 咨询锁按顺序处理待合并的 PR，不依赖 GitHub 分支保护规则。在 .kiln/merge.yml 开启 auto: true 并指定必需检查后，检查通过即可自动入队、更新分支重新校验、合并代码并创建下一个版本 tag。',
    f4Tag: '多目标分支队列',
    f5Title: '按锁文件准备七类构建工具，Runner 可按台升级回退',
    f5Body:
      '内置 Go、Node、pnpm、Bun、CMake、Ninja、sccache 七类工具，版本与校验摘要锁定在 .kiln/runtimes.lock 中，Runner 下载校验后在本地复用，30 天未用自动清理。macOS、Linux 与 Windows Runner 均可从控制台按台升级，保留双版本并在连续 3 次启动失败时自动退回旧版。',
    f5Tag: '双版本回退',
    f6Title: '沿用常见 workflow 结构，支持子模块与 Windows MSVC',
    f6Body:
      '配置文件放在 .kiln/workflows/ 下，保留 on、jobs、needs、if、matrix、services 与 Linux container: 写法，支持 BuildKit 多架构镜像、submodules 子模块安全检出，以及 Windows 宿主机声明式激活 MSVC 编译环境。日志与临时产物默认 12 小时后自动清理。',
    consoleKicker: '第 2 节 · 网页控制台说明',
    consoleTitle: '内嵌在 kiln-server 中的网页管理界面',
    consoleDesc:
      '网页控制台随 kiln-server 一起编译分发，无需额外部署前端服务。打开服务地址即可查看流水线进度、合并队列状态和构建机列表；列表每 5 秒自动更新，编辑表单或打开弹窗时自动暂停刷新。',
    dashLiveNote: '每 5 秒自动更新 · 输入内容或打开弹窗时暂停刷新',
    dashTablistAria: 'Dashboard 功能视图',
    dashTabRuns: '运行记录',
    dashTabMq: '合并队列',
    dashTabRunners: 'CI Runner',
    dashTabSettings: '设置与变量',
    archKicker: '第 3 节 · 网络连接与安全规则',
    archTitle: '组件连接关系与默认安全规则',
    archDesc:
      '阅读架构图时可以按左、中、右三列理解：左侧是触发事件的 GitHub App 与管理工具，中间是保存状态和密钥的 kiln-server 与 Postgres，右侧是主动连接过来的构建机与外部发布目标。',
    archDiagramAria:
      'Kiln 三列架构图：左侧为 GitHub App 与 kiln CLI / 网页控制台，中间为 kiln-server 控制面、Postgres 17 与 CAS 存储，右侧为仅发起出站连接的 kiln-runner（macOS、Linux、Windows）与 4 类外部发布目标。',
    archNoFork: '不接收 fork PR',
    archCliSub: '查看运行 · 生成令牌 · 修改配置',
    archServerL1: '任务规划 · 调度分配 · 网页控制台',
    archServerL2: '合并队列 · 自动打 tag · 密钥加密',
    archServerPill: '对外写操作与发布凭据均留在此处',
    archDbSub: '全部状态 · 32 张表',
    archCasSub: '日志与缓存 · 12h 清理',
    archRunnerSub: '无入站端口 · 临时 Git 令牌',
    archTargetsTitle: '4 类外部发布目标',
    archOutbound: '主动出站连接',
    archPublishSub: '由服务端直接推送',
    b1Title: '仅接入白名单账号下的自有仓库（C2）',
    b1Body:
      '服务端只接受 KILN_ALLOWED_ACCOUNTS 所列 GitHub 账号或组织的安装，其他账号安装后会自动卸载。来自外部 fork 仓库的 Pull Request 会直接忽略，不执行构建脚本。',
    b2Title: '密钥加密存储，源码与子模块令牌按次签发（D9 / D12）',
    b2Body:
      '环境变量中的 secret 与发布凭据由服务端使用 KILN_MASTER_KEY 加密落盘，无法再次读出明文。Runner 拉取主仓库与 repositories 中授权的私有 submodules 时均按单次操作签发短期只读令牌并立即吊销，且授权与公开子模块缓存分桶隔离。',
    b3Title: '只负责持续集成与标签发版（C8 / C15）',
    b3Body:
      'Kiln 不包含部署审批或人工确认门禁，正式发布统一由推送 v* 版本标签触发。workflow 只运行仓库内声明的命令，不支持引入第三方 GitHub Marketplace 的 uses: 插件。',
    b4Title: '按事件触发，默认关闭任务外网（C10 / C12）',
    b4Body:
      '服务端依靠 GitHub Webhook 驱动，不在启动或后台全量扫描仓库；若停机漏收事件，可通过控制台或命令行执行补对账。容器任务默认断开外网，只有显式填写 network: true 的任务才允许联网。',
    dogKicker: '第 4 节 · 配置文件详解',
    dogTitle: '如何编写仓库下的 .kiln/ 配置文件',
    dogDesc:
      '将配置文件放入仓库根目录的 .kiln/ 文件夹即可接入 Kiln。下面以 Kiln 仓库自身配置及官方 C++ 示例为例，逐一说明常用字段的写法和作用。',
    dogTablistAria: 'Kiln 配置文件示例',
    tabCiDesc: '并行运行 Windows 宿主机测试、前端打包缓存、文档检查与 Linux 测试构建。',
    tabRelDesc: '推送版本标签后编译 macOS、Linux 与 Windows 程序，集中发布 Release 与 npm。',
    tabDocDesc: '使用 BuildKit 分别构建 arm64 与 amd64 镜像，合并后推送 Docker Hub。',
    tabCppDesc: '跨平台 C++ 矩阵示例：锁定 CMake / Ninja / sccache，检出子模块并在 Windows 自动激活 MSVC。',
    tabMergeDesc: '指定 5 项必需检查（含 ci/windows），通过后自动入队、合并并打补丁 tag。',
    dogNoteTitle: '填写提示',
    viewOnGitHub: '在 GitHub 查看完整文件',
    qsKicker: '第 5 节 · 从零部署操作步骤',
    qsTitle: '按五个步骤完成首次部署与仓库接入',
    qsDesc:
      '建议先在左侧确认主机环境与必填环境变量，再按右侧 1 至 5 步依次执行。如果遇到网络反代或权限细节问题，可随时对照仓库中的 docs/DEPLOY.md 排查。',
    prereqTitle: '部署前准备',
    pre1Title: '服务端主机（kiln-server）',
    pre1Desc:
      '安装好 Docker Compose 的 Linux 主机（也可自备 Postgres 14+），并配置反代、Cloudflare Tunnel 或 Tailscale Funnel，将 HTTPS 流量转发到本机 127.0.0.1:8080。',
    pre2Title: '构建机（kiln-runner）',
    pre2Desc:
      '支持 darwin/arm64、linux/arm64、linux/amd64、windows/amd64 或 windows/arm64。可与服务端同机，也可装在家里或内网主机上（Windows 如需启用 msvc 编译 C++，安装 VS C++ Build Tools 后重启 Runner 即可）。',
    pre3Title: 'GitHub 账号与私有仓库',
    pre3Desc: '仓库所属的用户名或组织名需要填入服务端的 KILN_ALLOWED_ACCOUNTS。',
    installTitle: '程序获取方式',
    installLatestLink: '最新 Release →',
    thComp: '组件',
    thSource: '获取方式',
    thPlatform: '支持平台',
    platServer: 'Linux / macOS ARM64',
    platClient: 'macOS / Linux / Windows (x64, arm64)',
    installFooter:
      'Windows 可执行文件带 .exe 后缀；每个 Release 均附带 SHA256SUMS 校验和文件，Docker Compose 部署自带 Postgres 17。',
    envGuideTitle: 'server.env 常用必填项说明',
    envPublicDesc: '外部访问服务端的完整 HTTPS 地址，用于拼接 Webhook 与 Runner 注册命令。',
    envAdminDesc: '管理员初始登录令牌（至少 16 位字符），用 openssl rand -hex 24 生成。',
    envMasterDesc:
      '用于加密数据库中密钥的主密钥（openssl rand -hex 32）。请务必单独备份，丢失后已保存的 secret 无法解密。',
    envGhDesc:
      '分别填写第 1 步创建 GitHub App 时记下的 App ID、自行生成的 Webhook 密钥以及 .pem 私钥文件路径。',
    envAccountsDesc: '允许安装此 App 的 GitHub 用户名或组织名，多个名称用英文逗号分隔。',
    s1Title: '在 GitHub 创建并安装自用 GitHub App',
    s1Desc:
      '打开 GitHub Settings → Developer settings → GitHub Apps → New GitHub App，按下表填写关键字段。创建后记下 App ID，点击 Generate a private key 下载 .pem 私钥，最后点击 Install App 安装到需要构建的仓库。',
    s1Link: '查看 docs/DEPLOY.md 中的完整权限表 →',
    s2Title: '配置 server.env 并启动 kiln-server 与数据库',
    s2Desc:
      '克隆仓库进入 deploy/ 目录，将下载的私钥重命名为 github-app.pem，然后参照左侧列表填写 server.env 中的各项参数（将 <私钥> 替换为实际文件名）。',
    s2Verify:
      '确认方式：日志输出 GitHub App slug=… 与 kiln-server 已启动 后，用浏览器打开 KILN_PUBLIC_URL 并输入 KILN_ADMIN_TOKEN 即可进入控制台。',
    s3Title: '下载命令行与 Runner，使用一次性令牌注册构建机',
    s3Desc:
      '将 <os>-<arch> 替换为 darwin-arm64、linux-arm64、linux-amd64 或 windows-amd64（Windows 文件名带 .exe，PowerShell 请用 curl.exe 下载）。构建机以普通用户执行 enroll 与 doctor（Windows 数据目录需在本地 NTFS 分区）；Linux 额外执行 sudo loginctl enable-linger "$USER"，Windows 改用管理员 PowerShell 执行 kiln-runner service install。',
    s3Verify:
      '确认方式：kiln-runner doctor 显示环境检查通过后，在控制台的 CI Runner 页面可以看到这台机器显示为“在线”。',
    s4Title: '在业务仓库新建 .kiln/workflows/ci.yml 并推送代码',
    s4Desc:
      '下面以 Go 仓库为例（runtimes 内置支持 go、node、pnpm、bun、cmake、ninja、sccache；C++ 项目可按第 4 节示例添加 submodules 与 msvc）。kiln runtime lock 会生成带校验摘要的 .kiln/runtimes.lock，kiln lint 用于在推送前检查语法。',
    s4Verify:
      '确认方式：推送后打开 GitHub 仓库的提交页或 Pull Request 页面，会出现由 Kiln 写回的 ci (push) 与 ci / test 状态检查。',
    s5Title: '查看实时日志、配置自动发布与合并队列',
    s5Desc:
      '你可以在网页控制台点击任意任务查看依赖关系图与实时日志，也可以直接用 kiln 命令行查看运行记录。后续如需推送 v* 标签自动发版，请在控制台“设置”页添加发布凭据；如需启用合并队列，请参考第 4 节添加 .kiln/merge.yml。',
    docsKicker: '第 6 节 · 参考文档与自动检查',
    docsTitle: '深入阅读手册与仓库检查说明',
    docsDesc:
      '本页提供整体概览与首次部署指引。若需查阅全部配置字段、环境变量、协议细节或参与代码贡献，请按下方目录打开对应的仓库文档。',
    docsBoxTitle: '仓库文档目录（GitHub 上游）',
    d1Title: '部署与运维手册',
    d1Desc: '说明 GitHub App 创建、Server 与 Runner 安装升级、发布配置及常见问题排查。',
    d2Title: 'Workflow 语法手册',
    d2Desc: '列出 .kiln/workflows/*.yml 全部字段、表达式语法、runtimes.lock 与 kiln lint 用法。',
    d3Title: '模块规格索引',
    d3Desc: '汇总系统架构、调度执行、存储、发布与产品定位等各模块规格文档的入口。',
    d4Title: '已确认的设计决定（C1–C23 / D1–D12）',
    d4Desc: '集中记录项目遵循的各项前提约束与架构取舍。',
    d5Title: '决策记录目录',
    d5Desc: '说明具体方案背后的考虑、备选方案以及被否决的原因。',
    d6Title: 'HTTP 上传协议',
    d6Desc: '定义 release.uploads 的接口协议，方便自建下载站对接服务端。',
    d7Title: '控制台界面与多语言规范',
    d7Desc: '说明 Primer 配色、组件使用规范以及 docs/I18N.md 中的双语词典约定。',
    d8Title: '贡献指南与测试要求',
    d8Desc: '介绍提交 PR 前需执行的检查命令、进程内测试替身和代码约定。',
    gateBadge: '文档与代码检查',
    g1: '检查常驻文档字数是否超出上限',
    g2: '检查决策记录的目录分类与必填章节',
    g3: '检查 Markdown 相对链接与标题锚点是否有效',
    g4: '检查 AGENTS.md 入口约定与数据库迁移只追加规则',
    g5: '检查代码路径与规格文档对应关系及 lint 抑制数量',
    g6: '检查治理脚本同步状态与新增代码注释规范',
    archTestBadge: '架构边界测试',
    domShared: '共用层',
    domSharedSub: '17 张表',
    domCi: 'CI 领域',
    domCiSub: '10 张表',
    domMerge: '合并领域',
    domMergeSub: '5 张表',
    gateFooter:
      '在 go test 中自动扫描 macOS、Linux、Windows 六个目标平台，检查共用层、CI 领域与合并领域之间的包依赖关系和 32 张数据库表归属，并禁止业务代码使用 init() 或 unsafe。',
    commTitle: '开源协议与问题反馈',
    commDesc:
      'Kiln 基于 Apache-2.0 协议开源，代码托管于 GitHub，并在 LINUX DO 社区持续交流。如果你在部署或使用中遇到问题，欢迎提交 Issue；若发现安全隐患，请通过 GitHub Security Advisory 私下反馈。',
    commStar: '访问 GitHub 仓库',
    commLinuxDo: 'LINUX DO 社区',
    commIssues: '提交 Issue',
    footerSecurity: '安全反馈',
    pageTitle: 'Kiln（kilnflow.dev）使用与部署说明 — 自托管 CI、版本发布与合并队列',
  },
  en: {
    skipLink: 'Skip to main content',
    navAria: 'Primary navigation',
    navFeatures: 'Overview',
    navConsole: 'Web Console',
    navArch: 'Network & Security',
    navDogfood: 'Configuration',
    navQuickstart: 'Deployment',
    navDocs: 'Documentation',
    headerStart: 'Get Started',
    heroEyebrowTag: 'System Overview & Manual',
    heroTitle: 'Self-hosted CI for building, merging, and releasing private repositories on your own machines',
    heroLead:
      'Kiln replaces GitHub Actions self-hosted runners for Go, TypeScript, and C++ private repositories. It pairs a control plane (kiln-server and Postgres) with macOS, Linux, and Windows build machines (kiln-runner) and a management CLI (kiln). Builds run on your own hardware and report GitHub Check Runs, while the server handles releases and the merge queue.',
    heroCtaPrimary: 'Deployment Steps',
    heroCtaSecondary: 'GitHub Repository',
    heroCtaRelease: 'Download Binaries',
    copy: 'Copy',
    copied: 'Copied',
    fact1Val: '3 Binaries',
    fact1: 'Server, Runner, and CLI',
    fact2Val: '0 Inbound',
    fact2: 'Runners connect outbound',
    fact3Val: '4 Targets',
    fact3: 'Release, npm, OCI & HTTP',
    fact4Val: '12h / 30d',
    fact4: 'Logs & tool reuse',
    pipelineAria: 'Example of how Kiln executes its own repository pipeline',
    pipelineBadge: 'Repository example',
    pipelineHint: 'Select any job node below to read how that stage executes',
    pipelineTablistAria: 'Pipeline job nodes',
    stagePlan: 'Stage 1 · Web & Checks',
    stageVerify: 'Stage 2 · Test & Build',
    stagePublish: 'Stage 3 · Server Release',
    jobWebMeta: 'Reuses cached output',
    jobGovMeta: 'Runs 8 doc checks',
    jobTestMeta: 'Postgres race tests',
    jobBuildMeta: 'Compiles 3 binaries',
    jobPubMeta: 'Release & npm publish',
    jobDockerMeta: 'Multi-arch OCI push',
    featKicker: 'Section 1 · System Components & Workflow',
    featTitle: 'Six Core Mechanisms in Kiln',
    featDesc:
      'The cards below walk through how Kiln connects runners, reuses cached jobs, publishes releases, manages the merge queue, installs build runtimes, and cleans up temporary data. Labels map to entries in docs/decisions.md.',
    f1Title: 'Outbound runners on macOS, Linux, and Windows',
    f1Body:
      'An idle Mac mini, Linux box, Windows workstation, or cloud VM can serve as a build machine. Enrollment uses a one-time token to create an ed25519 key pair, and the runner polls the server outbound without needing a public IP or open inbound firewall ports.',
    f2Title: 'Jobs reuse cached results when inputs have not changed',
    f2Body:
      'During planning, the server hashes declared inputs, upstream artifact digests, and runtimes.lock via the Git Trees API. When a matching success entry exists, the job finishes immediately without taking a runner, and concurrent identical requests wait on the same result.',
    f2Tag: 'Coalesced keys',
    f3Title: 'The server performs releases so build machines never see keys',
    f3Body:
      'After a v* tag push, build machines only compile and upload artifacts. Checksum packaging and uploads to GitHub Release, npm, container registries, and HTTP upload servers are executed solely by kiln-server. With archive: none, compound suffixes (.tar.xz, .dSYM.tar.gz, .so.1.2.3) are preserved and .exe is never duplicated.',
    f4Title: 'Built-in serial merge queue with automatic version tagging',
    f4Body:
      'Each repository processes queued pull requests one at a time using a Postgres advisory lock, without requiring GitHub branch protection rules. Enabling auto: true with required checks in .kiln/merge.yml automatically enqueues, updates, re-checks, merges, and tags releases.',
    f4Tag: 'Per-branch queues',
    f5Title: 'Seven pinned build runtimes & per-host runner upgrades',
    f5Body:
      'Go, Node, pnpm, Bun, CMake, Ninja, and sccache versions and digests live in .kiln/runtimes.lock. Runners cache tools locally and remove entries idle for 30 days. macOS, Linux, and Windows runners upgrade individually from the console with two versions kept on disk and auto-rollback after 3 failed boots.',
    f5Tag: 'Dual-version rollback',
    f6Title: 'Familiar workflow syntax with submodules & Windows MSVC',
    f6Body:
      'Workflows live under .kiln/workflows/ and keep standard keys such as on, jobs, needs, if, matrix, services, and Linux container:, plus BuildKit multi-arch images, safe submodules checkout, and declarative MSVC activation on Windows hosts. Logs and artifacts purge after 12 hours.',
    consoleKicker: 'Section 2 · Web Console Guide',
    consoleTitle: 'Web Management Console Embedded in kiln-server',
    consoleDesc:
      'The management console is compiled into kiln-server, so you do not deploy a separate frontend service. Open the server URL to inspect runs, the merge queue, and runner status. Lists refresh every 5 seconds and pause automatically while you type or keep a dialog open.',
    dashLiveNote: 'Refreshes every 5s · Pauses while editing inputs or in dialogs',
    dashTablistAria: 'Dashboard view previews',
    dashTabRuns: 'Workflow runs',
    dashTabMq: 'Merge queue',
    dashTabRunners: 'CI Runners',
    dashTabSettings: 'Settings & vars',
    archKicker: 'Section 3 · Network & Security Rules',
    archTitle: 'Component Connections and Default Security Rules',
    archDesc:
      'Read the diagram from left to right: GitHub App and management tools on the left, kiln-server with Postgres and CAS storage in the middle, and outbound build machines plus external release targets on the right.',
    archDiagramAria:
      'Kiln 3-column architecture diagram: GitHub App and kiln CLI/Web UI on the left, kiln-server with Postgres 17 and CAS store in the center, and outbound macOS/Linux/Windows kiln-runner plus 4 external release targets on the right.',
    archNoFork: 'Ignores all fork PRs',
    archCliSub: 'Runs · Tokens · Settings',
    archServerL1: 'Planner · Scheduler · Web UI',
    archServerL2: 'Merge queue · Auto-tag · Secrets',
    archServerPill: 'Holds write access & secrets',
    archDbSub: 'State store · 32 tables',
    archCasSub: 'Logs & cache · 12h',
    archRunnerSub: 'No inbound ports · One-shot token',
    archTargetsTitle: '4 External Release Targets',
    archOutbound: 'Outbound RPC',
    archPublishSub: 'Published by Server',
    b1Title: 'Only allowlisted own-account repositories are accepted (C2)',
    b1Body:
      'The server only accepts installations belonging to accounts listed in KILN_ALLOWED_ACCOUNTS and uninstalls all others automatically. Pull requests from external forks are ignored and never execute build scripts.',
    b2Title: 'Encrypted secrets and one-shot repo/submodule tokens (D9 / D12)',
    b2Body:
      'Secrets and release credentials are encrypted with KILN_MASTER_KEY on the server and cannot be read back after saving. Fetching the main repo or private submodules listed in repositories uses short-lived per-operation tokens revoked immediately afterward, with isolated auth/public bare caches.',
    b3Title: 'Focused on CI and tag-based releases (C8 / C15)',
    b3Body:
      'Kiln does not include deployment approval steps; releases start only when a v* tag is pushed. Workflows run declared shell commands directly and do not support third-party GitHub Marketplace uses: actions.',
    b4Title: 'Event-driven updates and offline jobs by default (C10 / C12)',
    b4Body:
      'The server reacts to GitHub webhooks instead of scanning all repositories on startup or on a default timer. Missed events can be synced manually via reconcile. Jobs start without outbound network access unless network: true is explicitly set.',
    dogKicker: 'Section 4 · Configuration Guide',
    dogTitle: 'How to Write Configuration Files in .kiln/',
    dogDesc:
      'Add configuration files under the .kiln/ folder at your repository root. The five tabs below show Kiln’s own configuration plus the official C++ example and explain what each field does.',
    dogTablistAria: 'Kiln configuration examples',
    tabCiDesc: 'Runs native Windows host tests, cached web builds, doc checks, and Linux tests/builds in parallel.',
    tabRelDesc: 'Builds macOS, Linux, and Windows binaries on version tags and publishes Release and npm assets.',
    tabDocDesc: 'BuildKit builds for arm64 and amd64 merged into one multi-arch Docker Hub tag.',
    tabCppDesc: 'Cross-platform C++ matrix pinning CMake/Ninja/sccache with submodules and Windows MSVC.',
    tabMergeDesc: 'Five required checks (including ci/windows) that auto-enqueue, squash-merge, and cut patch tags.',
    dogNoteTitle: 'Configuration tip',
    viewOnGitHub: 'View full file on GitHub',
    qsKicker: 'Section 5 · Step-by-Step Deployment',
    qsTitle: 'Complete Your First Deployment in Five Steps',
    qsDesc:
      'Review the host requirements and required server.env variables on the left, then follow steps 1 through 5 on the right. See docs/DEPLOY.md for reverse-proxy details and troubleshooting.',
    prereqTitle: 'Before You Start',
    pre1Title: 'Server host (kiln-server)',
    pre1Desc:
      'A Linux host with Docker Compose (or Postgres 14+) behind a reverse proxy, Cloudflare Tunnel, or Tailscale Funnel forwarding HTTPS traffic to 127.0.0.1:8080.',
    pre2Title: 'Build host (kiln-runner)',
    pre2Desc:
      'darwin/arm64, linux/arm64, linux/amd64, windows/amd64, or windows/arm64. Install it on the server host or on any home/internal computer (install VS C++ Build Tools on Windows to enable msvc).',
    pre3Title: 'GitHub account and private repo',
    pre3Desc: 'The account or organization owning your repos must match KILN_ALLOWED_ACCOUNTS.',
    installTitle: 'Where to Download',
    installLatestLink: 'Latest release →',
    thComp: 'Component',
    thSource: 'Distribution',
    thPlatform: 'Platforms',
    platServer: 'Linux / macOS ARM64',
    platClient: 'macOS / Linux / Windows (x64, arm64)',
    installFooter: 'Windows binaries end with .exe. Every Release includes SHA256SUMS, and Docker Compose starts Postgres 17.',
    envGuideTitle: 'Required server.env Variables',
    envPublicDesc: 'Public HTTPS URL of kiln-server, used for webhook URLs and runner enrollment.',
    envAdminDesc: 'Initial admin login token (at least 16 chars), created with openssl rand -hex 24.',
    envMasterDesc:
      'Master key encrypting database secrets (openssl rand -hex 32). Back this up separately—saved secrets cannot be decrypted without it.',
    envGhDesc: 'App ID, Webhook Secret, and path to the .pem private key created in Step 1.',
    envAccountsDesc: 'Comma-separated GitHub usernames or organizations allowed to install the App.',
    s1Title: 'Create and install a private GitHub App',
    s1Desc:
      'Go to GitHub Settings → Developer settings → GitHub Apps → New GitHub App and fill in the fields below. Save the App ID, generate and download the .pem private key, and click Install App for the repositories you want Kiln to build.',
    s1Link: 'See the full permission table in docs/DEPLOY.md →',
    s2Title: 'Configure server.env and start kiln-server with Postgres',
    s2Desc:
      'Clone the repo into deploy/, save the downloaded private key as github-app.pem, and fill in server.env using the reference list on the left.',
    s2Verify:
      'How to verify: once logs print GitHub App slug=… and kiln-server started, open KILN_PUBLIC_URL in your browser and sign in with KILN_ADMIN_TOKEN.',
    s3Title: 'Download the CLI and runner, then enroll with a one-time token',
    s3Desc:
      'Replace <os>-<arch> with darwin-arm64, linux-arm64, linux-amd64, or windows-amd64 (Windows binaries end with .exe; use curl.exe in PowerShell). Run enroll and doctor as a regular user (use a local NTFS folder on Windows). On Linux run sudo loginctl enable-linger "$USER"; on Windows run kiln-runner service install from Administrator PowerShell.',
    s3Verify:
      'How to verify: kiln-runner doctor passes all checks, and the machine appears as online on the CI Runners tab in the console.',
    s4Title: 'Create .kiln/workflows/ci.yml in your repo and push',
    s4Desc:
      'This example targets a Go repo (built-in runtimes cover go, node, pnpm, bun, cmake, ninja, and sccache; C++ repos can add submodules and msvc as in Section 4). kiln runtime lock writes .kiln/runtimes.lock and kiln lint validates syntax locally.',
    s4Verify:
      'How to verify: after pushing, open the commit or Pull Request on GitHub to see the ci (push) and ci / test Check Runs.',
    s5Title: 'Inspect live logs, releases, and the merge queue',
    s5Desc:
      'Open any run in the web console for its job graph and live logs, or follow output from the kiln CLI. To publish on v* tags, configure credentials in Console Settings; to enable the merge queue, add .kiln/merge.yml.',
    docsKicker: 'Section 6 · Reference & Automated Checks',
    docsTitle: 'Reference Manuals and Automated Checks',
    docsDesc:
      'This page provides an overview and initial setup walkthrough. Use the directory below when you need full field references, environment variables, protocol contracts, or contributor rules.',
    docsBoxTitle: 'Repository documentation (upstream)',
    d1Title: 'Deployment and operations guide',
    d1Desc: 'Covers GitHub App creation, server and runner upgrades, release setup, and troubleshooting.',
    d2Title: 'Workflow syntax manual',
    d2Desc: 'Lists all .kiln/workflows/*.yml keys, expression rules, runtimes.lock, and kiln lint usage.',
    d3Title: 'Module specification index',
    d3Desc: 'Index linking to specs for architecture, scheduling, storage, releases, and product scope.',
    d4Title: 'Confirmed design decisions (C1–C23 / D1–D12)',
    d4Desc: 'Canonical text covering repository constraints and architectural trade-offs.',
    d5Title: 'Decision records',
    d5Desc: 'Background context, considered alternatives, and reasons choices were accepted or rejected.',
    d6Title: 'HTTP upload protocol',
    d6Desc: 'API specification for release.uploads when hosting a custom download server.',
    d7Title: 'Console design and i18n rules',
    d7Desc: 'Primer tokens, component rules, and bilingual dictionary checks in docs/I18N.md.',
    d8Title: 'Contributing and testing guide',
    d8Desc: 'Required local checks, in-process test doubles, and pull request conventions.',
    gateBadge: 'Doc & Hygiene Checks',
    g1: 'Checks standing docs stay within word limits',
    g2: 'Checks decision record folders and required sections',
    g3: 'Checks relative Markdown links and heading anchors',
    g4: 'Checks AGENTS.md delegation and append-only migrations',
    g5: 'Checks path-to-doc ownership and lint suppression counts',
    g6: 'Checks governance script sync and code comment rules',
    archTestBadge: 'Package Boundary Test',
    domShared: 'Shared',
    domSharedSub: '17 tables',
    domCi: 'CI Domain',
    domCiSub: '10 tables',
    domMerge: 'Merge Domain',
    domMergeSub: '5 tables',
    gateFooter:
      'Runs during go test across all 6 macOS, Linux, and Windows targets to verify dependency isolation across shared, CI, and merge packages, ownership of all 32 tables, and bans init() or unsafe in business code.',
    commTitle: 'License & Feedback',
    commDesc:
      'Kiln is open source under Apache-2.0 on GitHub and discussed in the LINUX DO community. Open an Issue if you run into problems during setup or usage; report security vulnerabilities privately via GitHub Security Advisories.',
    commStar: 'Visit GitHub Repository',
    commLinuxDo: 'LINUX DO Community',
    commIssues: 'Open an Issue',
    footerSecurity: 'Security',
    pageTitle: 'Kiln (kilnflow.dev) Manual & Deployment Guide — Self-Hosted CI, Releases & Merge Queue',
  },
};

const PIPELINE_LOGS = {
  web: {
    title: {
      'zh-CN': 'ci / web — 命中缓存时的执行过程',
      en: 'ci / web — executing on a cache hit',
    },
    meta: {
      'zh-CN': 'linux/arm64 · 命中缓存',
      en: 'linux/arm64 · cache hit',
    },
    lines: {
      'zh-CN': [
        { cls: 'log-muted', text: '读取 .kiln/workflows/ci.yml 中声明的输入范围' },
        { cls: 'log-cmd', text: '计算 web/、runtimes.lock 与任务配置的哈希值' },
        { cls: 'log-ok', text: '在服务端 action_cache 中找到相同哈希的成功记录' },
        { cls: '', text: '跳过向 Runner 派发任务，直接复用已有产物清单' },
        { cls: '', text: '此任务未声明任何 secret，不读取凭据' },
        { cls: '', text: '关联产物目录：internal/server/web/ui/dist/' },
        { cls: 'log-ok', text: '任务状态直接标记为 succeeded' },
        { cls: 'log-muted', text: '向 GitHub 写回 Check Run 状态：ci / web' },
      ],
      en: [
        { cls: 'log-muted', text: 'Read declared inputs from .kiln/workflows/ci.yml' },
        { cls: 'log-cmd', text: 'Hash web/, runtimes.lock, and the job definition' },
        { cls: 'log-ok', text: 'Match found in server action_cache for this key' },
        { cls: '', text: 'Skip runner dispatch and reuse stored output manifest' },
        { cls: '', text: 'No secrets requested by this job' },
        { cls: '', text: 'Reuse output path: internal/server/web/ui/dist/' },
        { cls: 'log-ok', text: 'Mark job state as succeeded immediately' },
        { cls: 'log-muted', text: 'Report Check Run back to GitHub: ci / web' },
      ],
    },
  },
  governance: {
    title: {
      'zh-CN': 'ci / governance — 文档与仓库检查过程',
      en: 'ci / governance — doc and repository checks',
    },
    meta: {
      'zh-CN': 'node:26 · 默认断网执行',
      en: 'node:26 · offline job',
    },
    lines: {
      'zh-CN': [
        { cls: 'log-muted', text: '未声明 network: true，容器默认断开外网运行' },
        { cls: 'log-cmd', text: '执行 make lint-docs 文档与规范检查' },
        { cls: 'log-ok', text: '检查常驻文档中英文字数是否在预算上限内' },
        { cls: 'log-ok', text: '检查 .agents/notes/ 的目录与必填章节' },
        { cls: 'log-ok', text: '检查仓库内 Markdown 相对链接与标题锚点' },
        { cls: 'log-ok', text: '检查 migrations/ 是否遵守只追加、不改旧文件' },
        { cls: 'log-ok', text: '检查治理脚本同步状态与代码注释规范' },
        { cls: 'log-muted', text: '向 GitHub 写回 Check Run：ci / governance' },
      ],
      en: [
        { cls: 'log-muted', text: 'network: true is omitted, so container runs offline' },
        { cls: 'log-cmd', text: 'Run make lint-docs across the repository' },
        { cls: 'log-ok', text: 'Verify standing docs stay inside word limits' },
        { cls: 'log-ok', text: 'Validate .agents/notes/ folders and headings' },
        { cls: 'log-ok', text: 'Resolve relative Markdown links and anchors' },
        { cls: 'log-ok', text: 'Confirm migrations/ only adds new files' },
        { cls: 'log-ok', text: 'Check governance script sync and comment rules' },
        { cls: 'log-muted', text: 'Report Check Run back to GitHub: ci / governance' },
      ],
    },
  },
  test: {
    title: {
      'zh-CN': 'ci / test — 启动数据库并运行竞态测试',
      en: 'ci / test — database service and race tests',
    },
    meta: {
      'zh-CN': 'golang:1.27.3 · 允许联网',
      en: 'golang:1.27.3 · network: true',
    },
    lines: {
      'zh-CN': [
        { cls: 'log-muted', text: '启动临时 Postgres 17 容器供测试连接' },
        { cls: 'log-cmd', text: '按声明开启 network: true 拉取依赖模块' },
        { cls: 'log-cmd', text: '执行 make lint-go 检查全部 6 个目标平台' },
        { cls: 'log-ok', text: 'golangci-lint 与 go mod tidy -diff 通过' },
        { cls: 'log-cmd', text: '执行 go vet 与 go test -race 全量测试' },
        { cls: 'log-ok', text: 'internal/archtest 六平台包依赖与表归属通过' },
        { cls: 'log-ok', text: 'kiln lint 校验 .kiln/ 配置无错误，清理测试容器' },
        { cls: 'log-muted', text: '向 GitHub 写回 Check Run：ci / test' },
      ],
      en: [
        { cls: 'log-muted', text: 'Start temporary Postgres 17 service container' },
        { cls: 'log-cmd', text: 'Enable network: true to fetch Go dependencies' },
        { cls: 'log-cmd', text: 'Run make lint-go across all 6 target platforms' },
        { cls: 'log-ok', text: 'golangci-lint and go mod tidy -diff pass' },
        { cls: 'log-cmd', text: 'Run go vet and full go test -race suite' },
        { cls: 'log-ok', text: 'internal/archtest passes on all 6 platforms' },
        { cls: 'log-ok', text: 'kiln lint passes on .kiln/, remove service container' },
        { cls: 'log-muted', text: 'Report Check Run back to GitHub: ci / test' },
      ],
    },
  },
  build: {
    title: {
      'zh-CN': 'ci / build — 编译内嵌控制台的可执行程序',
      en: 'ci / build — compiling binaries with embedded UI',
    },
    meta: {
      'zh-CN': 'linux/arm64 · 拉取 web.dist',
      en: 'linux/arm64 · fetch: web.dist',
    },
    lines: {
      'zh-CN': [
        { cls: 'log-muted', text: '等待前置任务 needs: [web] 执行成功' },
        { cls: 'log-cmd', text: '从服务端 CAS 取回前端产物 web.dist' },
        { cls: 'log-cmd', text: '放入 internal/server/web/ui/dist/ 准备内嵌' },
        { cls: 'log-cmd', text: '执行 CGO_ENABLED=0 make build 编译程序' },
        { cls: 'log-ok', text: '生成 kiln、kiln-runner 与 kiln-server 文件' },
        { cls: 'log-muted', text: '仅在此任务传入 github.sha，避免影响测试缓存' },
        { cls: 'log-ok', text: '上传产物校验和，状态标记为 succeeded' },
        { cls: 'log-muted', text: '向 GitHub 写回 Check Run：ci / build' },
      ],
      en: [
        { cls: 'log-muted', text: 'Wait until needs: [web] completes successfully' },
        { cls: 'log-cmd', text: 'Fetch web.dist artifact from server CAS storage' },
        { cls: 'log-cmd', text: 'Place files in internal/server/web/ui/dist/' },
        { cls: 'log-cmd', text: 'Run CGO_ENABLED=0 make build with commit SHA' },
        { cls: 'log-ok', text: 'Output kiln, kiln-runner, and kiln-server binaries' },
        { cls: 'log-muted', text: 'Isolate github.sha here so test cache stays reusable' },
        { cls: 'log-ok', text: 'Upload SHA256SUMS (12h TTL) and mark succeeded' },
        { cls: 'log-muted', text: 'Report Check Run back to GitHub: ci / build' },
      ],
    },
  },
  publish: {
    title: {
      'zh-CN': 'release / publish — 服务端发布 Release 与 npm',
      en: 'release / publish — server-side Release & npm',
    },
    meta: {
      'zh-CN': 'environment: release · 服务端执行',
      en: 'environment: release · server exec',
    },
    lines: {
      'zh-CN': [
        { cls: 'log-muted', text: '仅在推送 refs/tags/v* 标签时触发发布任务' },
        { cls: 'log-cmd', text: '校验 release 环境的分支/标签匹配规则' },
        { cls: 'log-ok', text: '汇总 macOS / Linux / Windows 产物与 SHA256SUMS' },
        { cls: 'log-warn', text: '第一步：先发布 @yuebanlaosiji/kilnflow-runner-*' },
        { cls: 'log-muted', text: '第二步：向 GitHub Release 提交附件（Windows 带 .exe）' },
        { cls: 'log-ok', text: '发布凭据始终留在服务端，未下发给构建机' },
        { cls: 'log-muted', text: '全部提交结束后记录最终发布结果' },
        { cls: 'log-muted', text: '向 GitHub 写回状态：release / publish' },
      ],
      en: [
        { cls: 'log-muted', text: 'Runs only when pushing a refs/tags/v* tag' },
        { cls: 'log-cmd', text: 'Verify tag matches the release environment policy' },
        { cls: 'log-ok', text: 'Collect macOS, Linux, Windows bins & SHA256SUMS' },
        { cls: 'log-warn', text: 'Phase 1: publish @yuebanlaosiji/kilnflow-runner-*' },
        { cls: 'log-muted', text: 'Phase 2: commit Release assets (.exe for Windows)' },
        { cls: 'log-ok', text: 'Release tokens remain encrypted on kiln-server' },
        { cls: 'log-muted', text: 'Record final release outcome after uploads finish' },
        { cls: 'log-muted', text: 'Report Check Run back to GitHub: release / publish' },
      ],
    },
  },
  docker: {
    title: {
      'zh-CN': 'docker / publish — 合并并推送多架构镜像',
      en: 'docker / publish — multi-arch OCI index push',
    },
    meta: {
      'zh-CN': 'environment: docker-release · 服务端执行',
      en: 'environment: docker-release · server exec',
    },
    lines: {
      'zh-CN': [
        { cls: 'log-muted', text: '取回 arm64 与 amd64 两个 OCI 镜像目录' },
        { cls: 'log-cmd', text: '校验 docker-release 环境的标签匹配规则' },
        { cls: 'log-ok', text: '在服务端合并为多架构 OCI 镜像索引' },
        { cls: 'log-cmd', text: '使用加密保存的 DOCKERHUB_TOKEN 登录仓库' },
        { cls: 'log-cmd', text: '推送 docker.io/hewenyulucky/kilnflow:<tag>' },
        { cls: 'log-ok', text: '仅在当前版本号最高时同步更新 latest 标签' },
        { cls: 'log-ok', text: '镜像时间戳固定为提交时间，便于复现' },
        { cls: 'log-muted', text: '向 GitHub 写回状态：docker / publish' },
      ],
      en: [
        { cls: 'log-muted', text: 'Fetch linux/arm64 and linux/amd64 OCI directories' },
        { cls: 'log-cmd', text: 'Check tag against docker-release policy' },
        { cls: 'log-ok', text: 'Merge both architectures into one OCI index' },
        { cls: 'log-cmd', text: 'Read encrypted DOCKERHUB_TOKEN on kiln-server' },
        { cls: 'log-cmd', text: 'Push docker.io/hewenyulucky/kilnflow:<tag>' },
        { cls: 'log-ok', text: 'Move latest tag only on the highest semver' },
        { cls: 'log-ok', text: 'Use commit time for reproducible image stamps' },
        { cls: 'log-muted', text: 'Report Check Run back to GitHub: docker / publish' },
      ],
    },
  },
};

const DOGFOOD_FILES = {
  ci: {
    path: '.kiln/workflows/ci.yml',
    caption: {
      'zh-CN': 'inputs 指定参与缓存计算的文件范围；windows 任务在原生 Windows 宿主机运行；services 为 test 启动临时 Postgres 容器；build 用 fetch 取回 web.dist 后再编译。',
      en: 'inputs sets cache scope; windows runs directly on a native Windows host; services launches temporary Postgres; build fetches web.dist before compiling.',
    },
    note: {
      'zh-CN': '这里把 VERSION=${{ github.sha }} 单独放在 build 任务里，避免每次提交哈希变化导致 test 任务的缓存失效；代码合入主分支且文件内容未变时，可直接复用 PR 阶段已经跑过的测试结果。',
      en: 'VERSION=${{ github.sha }} stays isolated inside build so changing commit SHAs do not invalidate test cache. When a PR merges with the same tree, test reuses the cached result.',
    },
    code: `name: ci
on:
  push:
    branches: [master]
  pull_request:
  workflow_dispatch: {}
jobs:
  windows:
    runs-on: windows/amd64
    runtimes: [go]
    network: true
    steps:
      - run: go test -count=1 -v -run 'Windows|LaunchSupervisor' ./internal/runner ./internal/runnerkit ./internal/toolchain
      - run: go build ./cmd/kiln ./cmd/kiln-runner
  web:
    runs-on: linux/arm64
    inputs: [web/, .kiln/runtimes.lock]
    runtimes: [pnpm]
    network: true
    toolcache:
      - { name: pnpm-store, env: PNPM_STORE_DIR }
    steps:
      - run: cd web && pnpm install --frozen-lockfile --store-dir "$PNPM_STORE_DIR" && pnpm lint && pnpm test
      - run: cd web && pnpm exec vite build
    outputs:
      dist: internal/server/web/ui/dist/
  governance:
    runs-on: linux/arm64
    inputs: ["**"]
    steps:
      - run: make lint-docs
  test:
    runs-on: linux/arm64
    inputs: ["**"]
    network: true
    services:
      postgres:
        image: docker.io/library/postgres@sha256:266d3c25...
        env: { POSTGRES_PASSWORD: kiln }
    steps:
      - run: make lint-go
      - run: make test-go
      - run: go run ./cmd/kiln lint
  build:
    needs: [web]
    runs-on: linux/arm64
    fetch:
      - from: web.dist
        to: internal/server/web/ui/dist/
    steps:
      - run: CGO_ENABLED=0 make build VERSION=\${{ github.sha }}`,
  },
  release: {
    path: '.kiln/workflows/release.yml',
    caption: {
      'zh-CN': 'build 矩阵与独立的 windows 任务分别在 macOS、Linux、Windows 上编译；environment: release 约束发布只能在 v* 标签下运行，由服务端统一上传 Release（Windows 保留 .exe）与 npm 包。',
      en: 'build matrix and the windows job compile on macOS, Linux, and Windows; environment: release restricts publishing to v* tags for server-side Release (.exe preserved) and npm uploads.',
    },
    note: {
      'zh-CN': '配置文件里不填写任何 npm token 或 GitHub token。kiln-server 会先上传公开 npm 升级包（Windows 包使用 os: [win32]、cpu: [x64]），再提交 GitHub Release 附件。',
      en: 'No npm or GitHub tokens appear in this YAML. kiln-server publishes npm upgrade packages (using os: [win32] and cpu: [x64] on Windows) before committing GitHub Release assets.',
    },
    code: `name: release
on:
  push:
    tags: ["v*", "!v*-docker-test*"]
  pull_request:
jobs:
  build:
    needs: [web]
    runs-on: \${{ matrix.os }}/\${{ matrix.arch }}
    runtimes: [go]
    strategy:
      max-parallel: 1
      matrix:
        include:
          - { os: darwin, arch: arm64 }
          - { os: linux, arch: arm64 }
          - { os: linux, arch: amd64 }
    fetch:
      - from: web.dist
        to: internal/server/web/ui/dist/
    steps:
      - run: bash .kiln/scripts/release-build.sh kiln-server kiln-runner kiln
  windows:
    runs-on: windows/amd64
    runtimes: [go]
    steps:
      - run: '& "$env:ProgramFiles\\Git\\bin\\bash.exe" .kiln/scripts/release-build.sh kiln-runner kiln'
    outputs:
      runner: dist/kiln-runner.exe
      cli: dist/kiln.exe
  publish:
    if: startsWith(github.ref, 'refs/tags/v')
    needs: [build, windows]
    environment: release
    release:
      assets:
        - { from: build.server, archive: none, name: "kiln-server-\${{ matrix.os }}-\${{ matrix.arch }}" }
        - { from: build.runner, archive: none, name: "kiln-runner-\${{ matrix.os }}-\${{ matrix.arch }}" }
        - { from: build.cli, archive: none, name: "kiln-\${{ matrix.os }}-\${{ matrix.arch }}" }
        - { from: windows.runner, archive: none, name: kiln-runner-windows-amd64 }
        - { from: windows.cli, archive: none, name: kiln-windows-amd64 }
      github: {}
      npm:
        - from: windows.runner
          name: kilnflow-runner-windows-amd64
          access: public
        - from: build.runner
          name: kilnflow-runner-\${{ matrix.os }}-\${{ matrix.arch }}
          access: public`,
  },
  docker: {
    path: '.kiln/workflows/docker.yml',
    caption: {
      'zh-CN': 'buildkit: true 表示把任务派发给启用了 BuildKit 的 Linux Runner；构建输出为 OCI 目录后，由服务端的 release.images 合并成多架构镜像并推送。',
      en: 'buildkit: true routes jobs to runners with BuildKit enabled. Each job outputs an OCI directory that release.images merges into a multi-arch manifest.',
    },
    note: {
      'zh-CN': 'SOURCE_DATE_EPOCH 使用提交时间（kiln.commit_time），保证镜像时间戳稳定；推送带有 -docker-test 的标签只做验收测试，不会覆盖 latest 标签或触发正式 Release。',
      en: 'SOURCE_DATE_EPOCH pins image timestamps to commit time. Tags containing -docker-test run verification pushes without updating latest or publishing a Release.',
    },
    code: `name: docker
on:
  push:
    tags: ["v*"]
  pull_request:
jobs:
  image:
    runs-on: linux/\${{ matrix.arch }}
    buildkit: true
    network: true
    strategy:
      max-parallel: 1
      matrix:
        arch: [arm64, amd64]
    env:
      TARGETPLATFORM: linux/\${{ matrix.arch }}
      VERSION: \${{ github.ref_name }}
      SOURCE_DATE_EPOCH: \${{ kiln.commit_time }}
    steps:
      - run: |
          buildctl build --progress plain \\
            --frontend dockerfile.v0 --local context=. --local dockerfile=deploy \\
            --opt platform="$TARGETPLATFORM" \\
            --output type=oci,dest=out/image,tar=false,rewrite-timestamp=true
    outputs:
      image: out/image/
  publish:
    if: startsWith(github.ref, 'refs/tags/v') && !contains(github.ref_name, '-docker-test')
    needs: [image]
    environment: docker-release
    release:
      images:
        - from: image.image
          name: docker.io/\${{ vars.DOCKERHUB_NAMESPACE }}/kilnflow
          tags: ["\${{ github.ref_name }}"]
          floating-tags: [latest]`,
  },
  cpp: {
    path: '.kiln/workflows/cpp-release.yml',
    url: `${UPSTREAM_BASE}/blob/master/docs/DEPLOY.md#75-跨平台-c-构建与打包示例`,
    caption: {
      'zh-CN': '一份矩阵同时覆盖 Linux、macOS 与 Windows：runtimes 自动安装锁定版本的 cmake、ninja、sccache；submodules: recursive 安全检出子模块；msvc 仅在 Windows 宿主机激活。',
      en: 'One matrix covers Linux, macOS, and Windows: runtimes installs pinned cmake, ninja, and sccache; submodules: recursive checks out submodules safely; msvc activates only on Windows.',
    },
    note: {
      'zh-CN': 'msvc 激活时会调用 vcvarsall.bat，同时把 runtimes.lock 锁定的 cmake、ninja、sccache 放在 PATH 前面，避免误用 VS 自带旧版工具。archive: none 会完整保留 .tar.xz、.dSYM.tar.gz 与 .so.1.2.3 等后缀。',
      en: 'Enabling msvc calls vcvarsall.bat while keeping pinned cmake, ninja, and sccache ahead of VS bundled tools in PATH. archive: none preserves compound suffixes such as .tar.xz, .dSYM.tar.gz, and .so.1.2.3.',
    },
    code: `name: cpp-release
on:
  push:
    tags: ["v*"]
  pull_request:
jobs:
  build:
    strategy:
      matrix:
        include:
          - { os: linux, arch: amd64 }
          - { os: darwin, arch: arm64 }
          - { os: windows, arch: amd64 }
    runs-on: \${{ matrix.os }}/\${{ matrix.arch }}
    msvc: \${{ matrix.os == 'windows' }}
    submodules: recursive
    runtimes: [cmake, ninja, sccache]
    toolcache:
      - { name: sccache, env: SCCACHE_DIR }
    steps:
      - run: |
          cmake -B build -G Ninja -DCMAKE_BUILD_TYPE=Release \\
            -DCMAKE_C_COMPILER_LAUNCHER=sccache -DCMAKE_CXX_COMPILER_LAUNCHER=sccache
          cmake --build build
          ctest --test-dir build --output-on-failure
          cmake --install build --prefix dist/sdk
          cpack --config build/CPackConfig.cmake -B dist/pkg
    outputs:
      sdk: dist/sdk/
      pkg: dist/pkg/*.tar.xz
  publish:
    if: startsWith(github.ref, 'refs/tags/v')
    needs: [build]
    environment: release
    release:
      assets:
        - { from: build.sdk, archive: tar.gz, name: "mylib-sdk-\${{ github.ref_name }}-\${{ matrix.os }}-\${{ matrix.arch }}" }
        - { from: build.pkg, archive: none, name: "mylib-\${{ github.ref_name }}-\${{ matrix.os }}-\${{ matrix.arch }}" }
      github: {}`,
  },
  merge: {
    path: '.kiln/merge.yml',
    caption: {
      'zh-CN': 'method 指定合并方式（squash / merge / rebase）；required 列出合入前必须通过的 5 项检查名称；开启 auto: true 后检查通过即自动排队合并；tag: {} 启用自动打版本 tag。',
      en: 'method chooses squash, merge, or rebase; required lists all 5 checks that must pass; auto: true enqueues passing PRs automatically; tag: {} enables automatic release tagging.',
    },
    note: {
      'zh-CN': '服务端始终从仓库默认分支读取 .kiln/merge.yml，因此 PR 分支无法自行放宽必需检查。合入时可给 PR 添加 release:minor / release:major / release:skip 调整版本号，或添加 kiln:hold 暂停自动入队。',
      en: 'The server always reads .kiln/merge.yml from the default branch so PRs cannot weaken checks. Add release:minor, release:major, or release:skip to control version bumps, or kiln:hold to pause auto-enqueue.',
    },
    code: `method: squash
required:
  - ci/web
  - ci/test
  - ci/build
  - ci/governance
  - ci/windows
auto: true
tag: {}`,
  },
};

const DASH_VIEWS = {
  runs: {
    'zh-CN': `
      <div class="dash-split">
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">运行记录 <span class="counter num">4</span></span>
            <span class="label label-attention">示例界面</span>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-success" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 16A8 8 0 1 1 8 0a8 8 0 0 1 0 16Zm3.78-9.72a.751.751 0 0 0-.018-1.042.751.751 0 0 0-1.042-.018L6.75 9.19 5.28 7.72a.751.751 0 0 0-1.042.018.751.751 0 0 0-.018 1.042l2 2a.75.75 0 0 0 1.06 0Z"/></svg>
              <div>
                <div class="run-title">ci · #56 <span class="label label-success">success</span></div>
                <div class="run-sub mono">hewenyu/kilnflow.dev · push · e001d27 · web 已复用缓存</div>
              </div>
              <div class="run-aside"><span class="ref-pill">master</span><span>linux / win</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-attention" width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true"><circle cx="8" cy="8" r="6" stroke="currentColor" stroke-width="2" opacity="0.25"/><path class="spin-ring" d="M8 2a6 6 0 0 1 6 6" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>
              <div>
                <div class="run-title">release · #55 <span class="label label-attention">running</span></div>
                <div class="run-sub mono">hewenyu/kilnflow.dev · tag · 服务端正在发布 npm 与 Release</div>
              </div>
              <div class="run-aside"><span class="ref-pill">v0.x.y</span><span>4 个平台</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-accent" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM1.5 8a6.5 6.5 0 1 0 13 0 6.5 6.5 0 0 0-13 0Zm7-3.25v2.992l2.028.812a.75.75 0 0 1-.557 1.392l-2.5-1A.751.751 0 0 1 7 8.25v-3.5a.75.75 0 0 1 1.5 0Z"/></svg>
              <div>
                <div class="run-title">ci · #57 <span class="label label-accent">queued</span></div>
                <div class="run-sub mono">排队原因：linux/arm64 正在执行 release 矩阵（max-parallel: 1）</div>
              </div>
              <div class="run-aside"><span class="ref-pill">pr/57</span><span>排队中</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-muted" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM1.5 8a6.5 6.5 0 1 0 13 0 6.5 6.5 0 0 0-13 0Zm7-3.25v2.992l2.028.812a.75.75 0 0 1-.557 1.392l-2.5-1A.751.751 0 0 1 7 8.25v-3.5a.75.75 0 0 1 1.5 0Z"/></svg>
              <div>
                <div class="run-title">docker · #54 <span class="label">purged</span></div>
                <div class="run-sub mono">超过 12 小时后已自动删除日志与产物，运行结果记录保留</div>
              </div>
              <div class="run-aside"><span class="ref-pill">v0.x.y</span><span>已清理</span></div>
            </div>
          </div>
        </div>
        <div class="box">
          <div class="box-header"><span class="box-header-title">界面刷新与数据显示说明</span></div>
          <div class="stat-grid">
            <div class="stat-grid-cell"><span class="stat-item-val num">5 秒</span><span class="stat-item-key">列表自动刷新</span></div>
            <div class="stat-grid-cell"><span class="stat-item-val num">2 MiB</span><span class="stat-item-key">日志默认加载尾部</span></div>
            <div class="stat-grid-cell"><span class="stat-item-val num">12 小时</span><span class="stat-item-key">日志与产物保留期</span></div>
            <div class="stat-grid-cell"><span class="stat-item-val num">中 / 英</span><span class="stat-item-key">界面语言即时切换</span></div>
          </div>
          <ul class="side-summary-list">
            <li><span class="side-summary-key"><span class="side-dot side-dot-ok"></span>mac-mini-arm64</span><span class="mono">空闲</span></li>
            <li><span class="side-summary-key"><span class="side-dot side-dot-warn"></span>home-linux-arm64</span><span class="mono">执行中</span></li>
            <li><span class="side-summary-key"><span class="side-dot side-dot-muted"></span>win-workstation-x64</span><span class="mono">暂停接单</span></li>
          </ul>
          <div class="box-footer">普通成员可查看日志、手动触发、取消或重跑任务；修改配置需管理员登录。</div>
        </div>
      </div>`,
    en: `
      <div class="dash-split">
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">Workflow runs <span class="counter num">4</span></span>
            <span class="label label-attention">Sample view</span>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-success" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 16A8 8 0 1 1 8 0a8 8 0 0 1 0 16Zm3.78-9.72a.751.751 0 0 0-.018-1.042.751.751 0 0 0-1.042-.018L6.75 9.19 5.28 7.72a.751.751 0 0 0-1.042.018.751.751 0 0 0-.018 1.042l2 2a.75.75 0 0 0 1.06 0Z"/></svg>
              <div>
                <div class="run-title">ci · #56 <span class="label label-success">success</span></div>
                <div class="run-sub mono">hewenyu/kilnflow.dev · push · e001d27 · web reused cache</div>
              </div>
              <div class="run-aside"><span class="ref-pill">master</span><span>linux / win</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-attention" width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true"><circle cx="8" cy="8" r="6" stroke="currentColor" stroke-width="2" opacity="0.25"/><path class="spin-ring" d="M8 2a6 6 0 0 1 6 6" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>
              <div>
                <div class="run-title">release · #55 <span class="label label-attention">running</span></div>
                <div class="run-sub mono">hewenyu/kilnflow.dev · tag · server publishing npm &amp; Release</div>
              </div>
              <div class="run-aside"><span class="ref-pill">v0.x.y</span><span>4 platforms</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-accent" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM1.5 8a6.5 6.5 0 1 0 13 0 6.5 6.5 0 0 0-13 0Zm7-3.25v2.992l2.028.812a.75.75 0 0 1-.557 1.392l-2.5-1A.751.751 0 0 1 7 8.25v-3.5a.75.75 0 0 1 1.5 0Z"/></svg>
              <div>
                <div class="run-title">ci · #57 <span class="label label-accent">queued</span></div>
                <div class="run-sub mono">Reason: linux/arm64 is busy with release matrix (max-parallel: 1)</div>
              </div>
              <div class="run-aside"><span class="ref-pill">pr/57</span><span>waiting</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-muted" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM1.5 8a6.5 6.5 0 1 0 13 0 6.5 6.5 0 0 0-13 0Zm7-3.25v2.992l2.028.812a.75.75 0 0 1-.557 1.392l-2.5-1A.751.751 0 0 1 7 8.25v-3.5a.75.75 0 0 1 1.5 0Z"/></svg>
              <div>
                <div class="run-title">docker · #54 <span class="label">purged</span></div>
                <div class="run-sub mono">Logs &amp; artifacts deleted after 12 hours; summary record retained</div>
              </div>
              <div class="run-aside"><span class="ref-pill">v0.x.y</span><span>cleaned</span></div>
            </div>
          </div>
        </div>
        <div class="box">
          <div class="box-header"><span class="box-header-title">Refresh &amp; display behavior</span></div>
          <div class="stat-grid">
            <div class="stat-grid-cell"><span class="stat-item-val num">5s</span><span class="stat-item-key">Auto-refresh interval</span></div>
            <div class="stat-grid-cell"><span class="stat-item-val num">2 MiB</span><span class="stat-item-key">Initial log tail</span></div>
            <div class="stat-grid-cell"><span class="stat-item-val num">12h</span><span class="stat-item-key">Log &amp; artifact TTL</span></div>
            <div class="stat-grid-cell"><span class="stat-item-val num">ZH / EN</span><span class="stat-item-key">Instant locale switch</span></div>
          </div>
          <ul class="side-summary-list">
            <li><span class="side-summary-key"><span class="side-dot side-dot-ok"></span>mac-mini-arm64</span><span class="mono">idle</span></li>
            <li><span class="side-summary-key"><span class="side-dot side-dot-warn"></span>home-linux-arm64</span><span class="mono">busy</span></li>
            <li><span class="side-summary-key"><span class="side-dot side-dot-muted"></span>win-workstation-x64</span><span class="mono">paused</span></li>
          </ul>
          <div class="box-footer">Members can view logs, trigger, cancel, or re-run jobs; changing settings requires an admin account.</div>
        </div>
      </div>`,
  },
  mq: {
    'zh-CN': `
      <div class="dash-split">
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">合并队列状态说明（示例）</span>
            <span class="label label-accent">串行执行</span>
          </div>
          <div class="table-scroll box-body-grow">
            <table class="data-table">
              <thead>
                <tr><th>PR 与目标分支</th><th>当前状态</th><th>说明</th></tr>
              </thead>
              <tbody>
                <tr>
                  <td><strong class="mono">#57</strong> → <span class="ref-pill">master</span></td>
                  <td><span class="label label-attention">队首校验中</span></td>
                  <td>检查已通过，但目标分支新增了 1 次提交；正在自动更新分支并重新校验</td>
                </tr>
                <tr>
                  <td><strong class="mono">#56</strong> → <span class="ref-pill">master</span></td>
                  <td><span class="label label-done">已合并</span></td>
                  <td>已完成 squash 合并，服务端正在按规则打下一个版本 tag 并规划发布</td>
                </tr>
                <tr>
                  <td><strong class="mono">#58</strong> → <span class="ref-pill">master</span></td>
                  <td><span class="label label-danger">已移出队列</span></td>
                  <td>检测到合并冲突，已留言提醒提交者处理；推送新提交后可重新入队</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div class="box-footer">队列状态保存在 Postgres 中，不依赖 GitHub 分支保护规则；留言与关闭 issue 操作先记录意图，最多执行一次（C19）。</div>
        </div>
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">PR 标签如何控制发版与入队</span>
            <span class="label label-success">C18</span>
          </div>
          <ul class="mini-list box-body-grow">
            <li><div><strong>无特殊标签</strong><span>默认递增补丁号（例如 v1.2.3 → v1.2.4）</span></div><span class="label">patch</span></li>
            <li><div><strong>release:minor / release:major</strong><span>改为递增次版本号或主版本号</span></div><span class="label label-accent">semver</span></li>
            <li><div><strong>release:skip</strong><span>正常合入发版分支，但本次不打 tag 也不触发发布</span></div><span class="label">skip</span></li>
            <li><div><strong>kiln:hold</strong><span>开启 auto: true 时暂缓自动入队，等待手动解除</span></div><span class="label label-attention">hold</span></li>
          </ul>
          <div class="box-footer">只有经 PR 合入发版分支的非 fork 提交才会参与自动打 tag 判定。</div>
        </div>
      </div>`,
    en: `
      <div class="dash-split">
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">Merge queue states (sample)</span>
            <span class="label label-accent">Serial executor</span>
          </div>
          <div class="table-scroll box-body-grow">
            <table class="data-table">
              <thead>
                <tr><th>PR / Target branch</th><th>State</th><th>Explanation</th></tr>
              </thead>
              <tbody>
                <tr>
                  <td><strong class="mono">#57</strong> → <span class="ref-pill">master</span></td>
                  <td><span class="label label-attention">Re-checking</span></td>
                  <td>Checks passed, but the base branch moved 1 commit ahead; updating and re-verifying</td>
                </tr>
                <tr>
                  <td><strong class="mono">#56</strong> → <span class="ref-pill">master</span></td>
                  <td><span class="label label-done">Merged</span></td>
                  <td>Squash merge finished; server is cutting the next version tag and planning releases</td>
                </tr>
                <tr>
                  <td><strong class="mono">#58</strong> → <span class="ref-pill">master</span></td>
                  <td><span class="label label-danger">Dequeued</span></td>
                  <td>Merge conflict detected; commented asking author to rebase before re-entering queue</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div class="box-footer">Queue state lives in Postgres without branch protection. Non-idempotent comments and issue closes record intent and run at most once (C19).</div>
        </div>
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">PR labels for tagging &amp; queueing</span>
            <span class="label label-success">C18</span>
          </div>
          <ul class="mini-list box-body-grow">
            <li><div><strong>No release label</strong><span>Bumps the patch version by default (e.g. v1.2.3 → v1.2.4)</span></div><span class="label">patch</span></li>
            <li><div><strong>release:minor / release:major</strong><span>Bumps the minor or major version instead</span></div><span class="label label-accent">semver</span></li>
            <li><div><strong>release:skip</strong><span>Merges into the release branch without tagging or publishing</span></div><span class="label">skip</span></li>
            <li><div><strong>kiln:hold</strong><span>Holds a PR out of the automatic queue until removed</span></div><span class="label label-attention">hold</span></li>
          </ul>
          <div class="box-footer">Only non-fork PR merges into the release branch trigger tag evaluation.</div>
        </div>
      </div>`,
  },
  runners: {
    'zh-CN': `
      <div class="dash-split">
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">CI Runner 列表 <span class="counter num">3</span></span>
            <span class="label label-success">区分连接与接单状态</span>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-success" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 16A8 8 0 1 1 8 0a8 8 0 0 1 0 16Zm3.78-9.72a.751.751 0 0 0-.018-1.042.751.751 0 0 0-1.042-.018L6.75 9.19 5.28 7.72a.751.751 0 0 0-1.042.018.751.751 0 0 0-.018 1.042l2 2a.75.75 0 0 0 1.06 0Z"/></svg>
              <div>
                <div class="run-title"><span class="mono">mac-mini-arm64</span> <span class="label label-success">在线</span> <span class="label label-success">接单中</span></div>
                <div class="run-sub mono">darwin/arm64 · host · 本地工具缓存保留 30 天</div>
              </div>
              <div class="run-aside"><span>已是最新</span><span>空闲</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-attention" width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true"><circle cx="8" cy="8" r="6" stroke="currentColor" stroke-width="2" opacity="0.25"/><path class="spin-ring" d="M8 2a6 6 0 0 1 6 6" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>
              <div>
                <div class="run-title"><span class="mono">home-linux-arm64</span> <span class="label label-success">在线</span> <span class="label label-attention">可以升级</span></div>
                <div class="run-sub mono">linux/arm64 · 支持主机、Docker 与 BuildKit</div>
              </div>
              <div class="run-aside"><span>按台升级</span><span>执行中</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-muted" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM3.965 13.096a6.5 6.5 0 0 0 9.131-9.131ZM1.5 8a6.474 6.474 0 0 0 1.404 4.035l9.131-9.131A6.499 6.499 0 0 0 1.5 8Z"/></svg>
              <div>
                <div class="run-title"><span class="mono">win-workstation-x64</span> <span class="label label-success">在线</span> <span class="label">已暂停接单</span></div>
                <div class="run-sub mono">windows/amd64 · host (pwsh) + msvc 能力</div>
              </div>
              <div class="run-aside"><span>已排空</span><span>维护中</span></div>
            </div>
          </div>
          <div class="box-footer">每台 Runner 分别展示“连接状态”（在线/离线）与“接单状态”（接单中/已暂停接单/可以升级），并支持查看和清理本地缓存。</div>
        </div>
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">Runner 按台升级流程说明</span>
            <span class="label label-accent">U1–U5</span>
          </div>
          <ul class="mini-list box-body-grow">
            <li><div><strong>校验 npm 包摘要</strong><span>仅下载管理员确认的版本，并核对 sha512 校验值</span></div></li>
            <li><div><strong>固定启动器切换版本</strong><span>本地保留新旧两个程序版本，由启动器负责切换</span></div></li>
            <li><div><strong>连续 3 次启动失败自动回退</strong><span>新版本健康检查失败后立即退回上一版本</span></div></li>
            <li><div><strong>等待正在执行的任务结束</strong><span>升级前先暂停接单，不会中途打断正在跑的构建</span></div></li>
          </ul>
          <div class="box-footer">launchd、systemd 与 Windows Service 共用同一套固定启动器升级和回退流程；升级包由 Runner 自行从 npm 拉取。</div>
        </div>
      </div>`,
    en: `
      <div class="dash-split">
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">CI Runners <span class="counter num">3</span></span>
            <span class="label label-success">Connection &amp; intake labels</span>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-success" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 16A8 8 0 1 1 8 0a8 8 0 0 1 0 16Zm3.78-9.72a.751.751 0 0 0-.018-1.042.751.751 0 0 0-1.042-.018L6.75 9.19 5.28 7.72a.751.751 0 0 0-1.042.018.751.751 0 0 0-.018 1.042l2 2a.75.75 0 0 0 1.06 0Z"/></svg>
              <div>
                <div class="run-title"><span class="mono">mac-mini-arm64</span> <span class="label label-success">online</span> <span class="label label-success">accepting</span></div>
                <div class="run-sub mono">darwin/arm64 · host · 30d local runtime cache</div>
              </div>
              <div class="run-aside"><span>Up to date</span><span>Idle</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-attention" width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true"><circle cx="8" cy="8" r="6" stroke="currentColor" stroke-width="2" opacity="0.25"/><path class="spin-ring" d="M8 2a6 6 0 0 1 6 6" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>
              <div>
                <div class="run-title"><span class="mono">home-linux-arm64</span> <span class="label label-success">online</span> <span class="label label-attention">upgrade ready</span></div>
                <div class="run-sub mono">linux/arm64 · host, Docker &amp; BuildKit</div>
              </div>
              <div class="run-aside"><span>Per-host</span><span>Running</span></div>
            </div>
          </div>
          <div class="box-row box-row-hover">
            <div class="run-row">
              <svg class="status-icon status-muted" width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM3.965 13.096a6.5 6.5 0 0 0 9.131-9.131ZM1.5 8a6.474 6.474 0 0 0 1.404 4.035l9.131-9.131A6.499 6.499 0 0 0 1.5 8Z"/></svg>
              <div>
                <div class="run-title"><span class="mono">win-workstation-x64</span> <span class="label label-success">online</span> <span class="label">paused</span></div>
                <div class="run-sub mono">windows/amd64 · host (pwsh) + msvc</div>
              </div>
              <div class="run-aside"><span>Drained</span><span>Maintenance</span></div>
            </div>
          </div>
          <div class="box-footer">Each runner displays separate labels for connection status and job intake, with cache preview and scoped cleanup actions.</div>
        </div>
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">Per-host upgrade steps</span>
            <span class="label label-accent">U1–U5</span>
          </div>
          <ul class="mini-list box-body-grow">
            <li><div><strong>Verify npm package digest</strong><span>Installs only admin-selected versions after sha512 verification</span></div></li>
            <li><div><strong>Fixed launcher switches versions</strong><span>Keeps both previous and new binaries on disk</span></div></li>
            <li><div><strong>Auto-revert after 3 failures</strong><span>Rolls back immediately if startup health checks fail</span></div></li>
            <li><div><strong>Waits for running jobs to finish</strong><span>Drains intake first so active builds are never interrupted</span></div></li>
          </ul>
          <div class="box-footer">launchd, systemd, and Windows Service share the same fixed-launcher upgrade and rollback flow; runners fetch packages directly from npm.</div>
        </div>
      </div>`,
  },
  settings: {
    'zh-CN': `
      <div class="dash-split-settings">
        <div class="box">
          <div class="box-header"><span class="box-header-title">设置菜单</span></div>
          <ul class="settings-nav-list box-body-grow">
            <li class="settings-nav-item"><span>连接与发布凭据</span></li>
            <li class="settings-nav-item"><span>变量与密钥</span></li>
            <li class="settings-nav-item is-active"><span>环境与发布策略</span><span class="counter num">3</span></li>
            <li class="settings-nav-item"><span>仓库与补对账</span></li>
            <li class="settings-nav-item"><span>登录与身份</span></li>
          </ul>
          <div class="box-footer">仅管理员账号可见（C11）</div>
        </div>
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">变量与发布环境（C9）</span>
            <span class="label label-accent">不读取 GitHub Settings</span>
          </div>
          <div class="table-scroll box-body-grow">
            <table class="data-table">
              <thead>
                <tr><th>配置项 / 环境名</th><th>作用范围</th><th>允许触发的引用</th><th>凭据保存方式</th></tr>
              </thead>
              <tbody>
                <tr>
                  <td><strong class="mono">release</strong></td>
                  <td><span class="label">环境级</span></td>
                  <td><code>refs/tags/v*</code>（无审批）</td>
                  <td><span class="label label-success">使用 GitHub App 权限</span></td>
                </tr>
                <tr>
                  <td><strong class="mono">docker-release</strong></td>
                  <td><span class="label">账号级</span></td>
                  <td><code>refs/tags/v*</code></td>
                  <td><span class="label">保存后不可读回明文</span></td>
                </tr>
                <tr>
                  <td><strong class="mono">npm_accounts</strong></td>
                  <td><span class="label">账号级</span></td>
                  <td>workflow 仅填写短包名</td>
                  <td><span class="label">主密钥加密保存</span></td>
                </tr>
                <tr>
                  <td><strong class="mono">upload_targets</strong></td>
                  <td><span class="label">仓库 / 环境</span></td>
                  <td>HTTP 上传协议 v1</td>
                  <td><span class="label">出错时不会回显密钥</span></td>
                </tr>
              </tbody>
            </table>
          </div>
          <div class="box-footer">支持账号级、仓库级与环境级三层配置并标明覆盖关系。所有 secret 均使用 KILN_MASTER_KEY 加密，保存后无法在界面上读取明文。</div>
        </div>
      </div>`,
    en: `
      <div class="dash-split-settings">
        <div class="box">
          <div class="box-header"><span class="box-header-title">Settings menu</span></div>
          <ul class="settings-nav-list box-body-grow">
            <li class="settings-nav-item"><span>Connections &amp; credentials</span></li>
            <li class="settings-nav-item"><span>Variables &amp; secrets</span></li>
            <li class="settings-nav-item is-active"><span>Environments</span><span class="counter num">3</span></li>
            <li class="settings-nav-item"><span>Repos &amp; reconcile</span></li>
            <li class="settings-nav-item"><span>Auth &amp; identity</span></li>
          </ul>
          <div class="box-footer">Visible to admins only (C11)</div>
        </div>
        <div class="box">
          <div class="box-header">
            <span class="box-header-title">Variables &amp; release environments (C9)</span>
            <span class="label label-accent">Does not read GitHub Settings</span>
          </div>
          <div class="table-scroll box-body-grow">
            <table class="data-table">
              <thead>
                <tr><th>Name / Environment</th><th>Scope</th><th>Allowed refs</th><th>Credential storage</th></tr>
              </thead>
              <tbody>
                <tr>
                  <td><strong class="mono">release</strong></td>
                  <td><span class="label">environment</span></td>
                  <td><code>refs/tags/v*</code> (no approval)</td>
                  <td><span class="label label-success">Uses GitHub App rights</span></td>
                </tr>
                <tr>
                  <td><strong class="mono">docker-release</strong></td>
                  <td><span class="label">account</span></td>
                  <td><code>refs/tags/v*</code></td>
                  <td><span class="label">Write-only after save</span></td>
                </tr>
                <tr>
                  <td><strong class="mono">npm_accounts</strong></td>
                  <td><span class="label">account</span></td>
                  <td>Short package name in YAML</td>
                  <td><span class="label">Encrypted with master key</span></td>
                </tr>
                <tr>
                  <td><strong class="mono">upload_targets</strong></td>
                  <td><span class="label">repo / env</span></td>
                  <td>HTTP Upload Protocol v1</td>
                  <td><span class="label">Never echoed on errors</span></td>
                </tr>
              </tbody>
            </table>
          </div>
          <div class="box-footer">Supports account, repository, and environment scopes with clear overrides. Secrets are encrypted with KILN_MASTER_KEY and cannot be read back.</div>
        </div>
      </div>`,
  },
};

const CMD_SNIPPETS = {
  'cmd-step-2': {
    'zh-CN': `git clone https://github.com/hewenyu/kilnflow.dev.git && cd kilnflow.dev/deploy
cp server.env.example server.env && cp <私钥>.pem github-app.pem
openssl rand -hex 24 && openssl rand -hex 32
docker compose up -d && docker compose logs -f server`,
    en: `git clone https://github.com/hewenyu/kilnflow.dev.git && cd kilnflow.dev/deploy
cp server.env.example server.env && cp <private-key>.pem github-app.pem
openssl rand -hex 24 && openssl rand -hex 32
docker compose up -d && docker compose logs -f server`,
  },
  'cmd-step-3': {
    'zh-CN': `for p in kiln kiln-runner; do
  curl -fL -o "$p" "https://github.com/hewenyu/kilnflow.dev/releases/latest/download/$p-<os>-<arch>"
done
chmod +x kiln kiln-runner && sudo mv kiln kiln-runner /usr/local/bin/
kiln login --server https://<你的域名> && kiln runner token
kiln-runner enroll --server https://<你的域名> --token <注册令牌> --name <名称>
kiln-runner doctor && kiln-runner service install`,
    en: `for p in kiln kiln-runner; do
  curl -fL -o "$p" "https://github.com/hewenyu/kilnflow.dev/releases/latest/download/$p-<os>-<arch>"
done
chmod +x kiln kiln-runner && sudo mv kiln kiln-runner /usr/local/bin/
kiln login --server https://<your-domain> && kiln runner token
kiln-runner enroll --server https://<your-domain> --token <enroll-token> --name <name>
kiln-runner doctor && kiln-runner service install`,
  },
  'cmd-step-4': {
    'zh-CN': `mkdir -p .kiln/workflows
cat > .kiln/workflows/ci.yml <<'EOF'
name: ci
on: { push: { branches: [main] }, pull_request: {} }
jobs:
  test:
    runs-on: linux/amd64
    runtimes: [go]
    network: true
    steps:
      - run: go test ./...
EOF
kiln runtime lock && kiln lint
git add .kiln && git commit -m "chore: 加入 Kiln CI" && git push`,
    en: `mkdir -p .kiln/workflows
cat > .kiln/workflows/ci.yml <<'EOF'
name: ci
on: { push: { branches: [main] }, pull_request: {} }
jobs:
  test:
    runs-on: linux/amd64
    runtimes: [go]
    network: true
    steps:
      - run: go test ./...
EOF
kiln runtime lock && kiln lint
git add .kiln && git commit -m "chore: add Kiln CI" && git push`,
  },
};

const copyTimers = new WeakMap();

function readStorage(key) {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}

function writeStorage(key, value) {
  try {
    localStorage.setItem(key, value);
  } catch {}
}

function currentEffectiveTheme() {
  const forced = document.documentElement.dataset.theme;
  if (forced === 'light' || forced === 'dark') {
    return forced;
  }
  return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
}

function syncThemeIcon() {
  const theme = currentEffectiveTheme();
  const sun = document.getElementById('theme-icon-sun');
  const moon = document.getElementById('theme-icon-moon');
  if (sun && moon) {
    sun.toggleAttribute('hidden', theme === 'dark');
    moon.toggleAttribute('hidden', theme !== 'dark');
  }
}

function bindTablist(container, onActivate) {
  if (!container) return;
  const tabs = Array.from(container.querySelectorAll('[role="tab"]'));
  tabs.forEach((tab, index) => {
    tab.addEventListener('click', () => {
      activate(index, false);
    });
    tab.addEventListener('keydown', (event) => {
      let next = -1;
      if (event.key === 'ArrowRight' || event.key === 'ArrowDown') {
        next = (index + 1) % tabs.length;
      } else if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') {
        next = (index - 1 + tabs.length) % tabs.length;
      } else if (event.key === 'Home') {
        next = 0;
      } else if (event.key === 'End') {
        next = tabs.length - 1;
      }
      if (next >= 0) {
        event.preventDefault();
        activate(next, true);
      }
    });
  });

  function activate(targetIndex, focusTab) {
    tabs.forEach((item, idx) => {
      const selected = idx === targetIndex;
      item.setAttribute('aria-selected', selected ? 'true' : 'false');
      item.classList.toggle('is-selected', selected);
      item.tabIndex = selected ? 0 : -1;
    });
    const activeTab = tabs[targetIndex];
    if (focusTab && activeTab) {
      activeTab.focus();
    }
    if (activeTab) {
      onActivate(activeTab);
    }
  }
}

function copyText(text) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    return navigator.clipboard.writeText(text).catch(() => fallbackCopy(text));
  }
  return fallbackCopy(text);
}

function fallbackCopy(text) {
  return new Promise((resolve, reject) => {
    const area = document.createElement('textarea');
    area.value = text;
    area.setAttribute('readonly', 'true');
    area.style.position = 'fixed';
    area.style.opacity = '0';
    document.body.appendChild(area);
    area.select();
    try {
      document.execCommand('copy');
      resolve();
    } catch (error) {
      reject(error);
    } finally {
      document.body.removeChild(area);
    }
  });
}

function flashCopied(button, getLocale) {
  const prevTimer = copyTimers.get(button);
  if (prevTimer !== undefined) {
    window.clearTimeout(prevTimer);
  }
  button.textContent = I18N[getLocale()].copied;
  button.classList.add('is-copied');
  const nextTimer = window.setTimeout(() => {
    button.textContent = I18N[getLocale()].copy;
    button.classList.remove('is-copied');
    copyTimers.delete(button);
  }, 1600);
  copyTimers.set(button, nextTimer);
}

function renderCodeLines(container, source) {
  container.replaceChildren();
  const lines = source.split('\n');
  lines.forEach((rawLine, index) => {
    const row = document.createElement('div');
    row.className = 'log-line';
    const ln = document.createElement('span');
    ln.className = 'log-ln';
    ln.textContent = String(index + 1);
    const text = document.createElement('span');
    const trimmed = rawLine.trim();
    let cls = 'log-text';
    if (
      trimmed.startsWith('name:') ||
      trimmed.startsWith('on:') ||
      trimmed.startsWith('jobs:') ||
      trimmed.startsWith('method:') ||
      trimmed.startsWith('required:') ||
      trimmed.startsWith('auto:') ||
      trimmed.startsWith('tag:')
    ) {
      cls = 'log-text log-cmd';
    } else if (trimmed.startsWith('- run:') || trimmed.startsWith('runs-on:') || trimmed.startsWith('environment:') || trimmed.startsWith('msvc:') || trimmed.startsWith('submodules:')) {
      cls = 'log-text log-ok';
    }
    text.className = cls;
    text.textContent = rawLine === '' ? ' ' : rawLine;
    row.append(ln, text);
    container.append(row);
  });
}

function init() {
  let locale = readStorage(STORAGE_LOCALE_KEY) === 'en' ? 'en' : 'zh-CN';
  let activeJob = 'web';
  let activeDash = 'runs';
  let activeCode = 'ci';

  const langToggle = document.getElementById('lang-toggle');
  const themeToggle = document.getElementById('theme-toggle');
  const pipelinePanel = document.getElementById('pipeline-log-panel');
  const pipelineTitle = document.getElementById('pipeline-log-title');
  const pipelineMeta = document.getElementById('pipeline-log-meta');
  const pipelineBody = document.getElementById('pipeline-log-body');
  const dashPanel = document.getElementById('dash-panel');
  const codePanel = document.getElementById('code-panel');
  const codeFileBadge = document.getElementById('code-file-badge');
  const codeCaption = document.getElementById('code-caption');
  const codeNote = document.getElementById('code-note');
  const codeLines = document.getElementById('code-lines');
  const codeLink = document.getElementById('code-github-link');
  const codeCopyBtn = document.getElementById('code-copy-btn');

  function renderPipelineLog() {
    const entry = PIPELINE_LOGS[activeJob] || PIPELINE_LOGS.web;
    if (pipelineTitle) pipelineTitle.textContent = entry.title[locale];
    if (pipelineMeta) pipelineMeta.textContent = entry.meta[locale];
    if (pipelinePanel) pipelinePanel.setAttribute('aria-labelledby', `job-tab-${activeJob}`);
    if (!pipelineBody) return;
    pipelineBody.replaceChildren();
    entry.lines[locale].forEach((line, index) => {
      const row = document.createElement('div');
      row.className = 'log-line';
      const ln = document.createElement('span');
      ln.className = 'log-ln';
      ln.textContent = String(index + 1);
      const text = document.createElement('span');
      text.className = line.cls ? `log-text ${line.cls}` : 'log-text';
      text.textContent = line.text;
      row.append(ln, text);
      pipelineBody.append(row);
    });
  }

  function renderDash() {
    const view = DASH_VIEWS[activeDash] || DASH_VIEWS.runs;
    if (dashPanel) {
      dashPanel.setAttribute('aria-labelledby', `dash-tab-${activeDash}`);
      dashPanel.innerHTML = view[locale];
    }
  }

  function renderCode() {
    const item = DOGFOOD_FILES[activeCode] || DOGFOOD_FILES.ci;
    if (codePanel) codePanel.setAttribute('aria-labelledby', `code-tab-${activeCode}`);
    if (codeFileBadge) codeFileBadge.textContent = item.path;
    if (codeCaption) codeCaption.textContent = item.caption[locale];
    if (codeNote) codeNote.textContent = item.note[locale];
    if (codeLines) renderCodeLines(codeLines, item.code);
    if (codeLink) codeLink.href = item.url || `${UPSTREAM_BASE}/blob/master/${item.path}`;
  }

  function applyLocale() {
    const dict = I18N[locale];
    document.documentElement.lang = locale;
    document.title = dict.pageTitle;
    document.querySelectorAll('[data-i18n]').forEach((node) => {
      const key = node.getAttribute('data-i18n');
      if (key && dict[key] !== undefined) {
        node.textContent = dict[key];
      }
    });
    document.querySelectorAll('.copy-btn').forEach((button) => {
      const timer = copyTimers.get(button);
      if (timer !== undefined) {
        window.clearTimeout(timer);
        copyTimers.delete(button);
      }
      button.classList.remove('is-copied');
      button.textContent = dict.copy;
    });
    Object.entries(CMD_SNIPPETS).forEach(([id, snippets]) => {
      const el = document.getElementById(id);
      if (el) el.textContent = snippets[locale];
    });
    document.querySelectorAll('[data-i18n-aria-label]').forEach((node) => {
      const key = node.getAttribute('data-i18n-aria-label');
      if (key && dict[key] !== undefined) {
        node.setAttribute('aria-label', dict[key]);
      }
    });
    if (langToggle) {
      langToggle.textContent = locale === 'zh-CN' ? 'EN' : '中文';
    }
    renderPipelineLog();
    renderDash();
    renderCode();
  }

  if (langToggle) {
    langToggle.addEventListener('click', () => {
      locale = locale === 'zh-CN' ? 'en' : 'zh-CN';
      writeStorage(STORAGE_LOCALE_KEY, locale);
      applyLocale();
    });
  }

  if (themeToggle) {
    themeToggle.addEventListener('click', () => {
      const next = currentEffectiveTheme() === 'dark' ? 'light' : 'dark';
      document.documentElement.dataset.theme = next;
      writeStorage(STORAGE_THEME_KEY, next);
      syncThemeIcon();
    });
  }

  window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', syncThemeIcon);

  bindTablist(document.querySelector('.job-stages'), (tab) => {
    activeJob = tab.dataset.job || 'web';
    renderPipelineLog();
  });

  bindTablist(document.querySelector('.underline-tabs'), (tab) => {
    activeDash = tab.dataset.dash || 'runs';
    renderDash();
  });

  bindTablist(document.querySelector('.code-file-list'), (tab) => {
    activeCode = tab.dataset.code || 'ci';
    renderCode();
  });

  if (codeCopyBtn) {
    codeCopyBtn.addEventListener('click', () => {
      const item = DOGFOOD_FILES[activeCode] || DOGFOOD_FILES.ci;
      copyText(item.code).then(() => flashCopied(codeCopyBtn, () => locale));
    });
  }

  document.querySelectorAll('[data-copy]').forEach((button) => {
    button.addEventListener('click', () => {
      const value = button.getAttribute('data-copy');
      if (value) {
        copyText(value).then(() => flashCopied(button, () => locale));
      }
    });
  });

  document.querySelectorAll('[data-copy-target="cmd-box"]').forEach((button) => {
    button.addEventListener('click', () => {
      const box = button.closest('.cmd-box');
      const pre = box ? box.querySelector('pre') : null;
      const text = pre ? pre.textContent || '' : '';
      if (text) {
        copyText(text.trim()).then(() => flashCopied(button, () => locale));
      }
    });
  });

  syncThemeIcon();
  applyLocale();
}

init();
