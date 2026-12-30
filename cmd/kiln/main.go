// kiln 是 Kiln 的命令行工具：管理 Server（runner、secret、变量、environment、run）和本地检查（lint、runtime lock）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"connectrpc.com/connect"

	"github.com/hewenyu/kilnflow.dev/internal/buildinfo"
)

const usage = `用法：kiln <命令> [参数] [--json]

连接与运维
  login --server URL [--token TOKEN]        保存 Server 地址和 admin token（不给 --token 时从标准输入读取）
  status                                    总览：24h 运行统计、进行中/排队/最近失败 run、Runner 概况与初始设置待办
  overview                                  同 status
  ops                                       Server 运维信息：版本、公网地址、App、OAuth、主密钥、Outbox 与最近仓库刷新
  admin [status]                            管理员绑定的 GitHub 账号和 Dashboard 的 admin token 登录状态
  admin token-login on|off                  开启 / 关闭 Dashboard 的 admin token 登录（关闭前先在 Dashboard 绑定 GitHub 账号）
  admin unbind                              解除绑定的 GitHub 账号（同时恢复 admin token 登录）
  admin members                             列出有权限登录 Dashboard 的成员、角色与最近登录时间
  admin activity [--actor A] [--before ID] [-n 50]
                                            查看审计日志（支持按操作者筛选与游标翻页）

Runner
  runner token [--pool P] [--ttl 分钟]      生成 CI Runner 一次性注册令牌
  runner list [--state S] [--pool P]        CI Runner 列表（含弹性临时/Spot 标记与启动中的弹性实例）
  runner get NAME                           单台 CI Runner 详情、正在执行的任务与升级历史（别名 inspect）
  runner drain NAME | undrain NAME | revoke NAME
  runner delete NAME                        删除已吊销、没有未结束任务的 Runner（名称可重新注册，尝试记录保留名称）
  runner cache NAME                         Runner 上报的本地缓存：类别、仓库、大小、最后使用和到期时间，上一次清理的结果
  runner cache purge NAME [--repo R] [--kind K ...] [--domain D] [--dry-run]
                                            清理 Runner 的本地缓存（先预览；Runner 在没有正在执行的 job 时执行）
  runner upgrade                            按台升级：registry、每台 Runner 的版本、npm 上的最新版本、升级请求
  runner upgrade start RUNNER [VERSION]     把这台 Runner 升级到它查到的最新版本（start 可省略）；cancel RUNNER 取消
  runner upgrade check [RUNNER]             让 Runner 立即查询最新版本；registry URL|default 设置 npm registry

仓库、run 与 job
  repo list [--q Q] [--active]              列出 Kiln 中的仓库与最近刷新状态（只读本地数据，不请求 GitHub）
  repo sync                                 刷新仓库目录：列出 App 的安装和仓库（不读取分支、tag、PR）
  repo reconcile REPO                       对一个仓库补对账，补上漏掉的 webhook（第一次只记录基线）
  cache bump REPO                           让该仓库的全部缓存失效
  runs [--repo R] [--state S] [--workflow W] [--ref REF] [--actor A] [--before ID | --after ID] [-n 30]
                                            最近的 run（支持多维度筛选与游标翻页）
  run ID [--rerun N]                        run 详情、历史 rerun、活动记录、PR 合并队列状态和 job 列表
  job ID                                    job 详情、尝试历史、排队位置、产物与发布结果
  job outputs ID | job release ID           快捷查看 job 产物清单或发布目标结果
  job download JOB_ID --output O --path P [-o FILE]
                                            获取短期 CAS 预签名地址并下载产物文件
  logs JOB_ID [-f] [--attempt ID] [--tail] [-o FILE]
                                            job 日志（-f 持续输出，--tail 从尾部读取，-o FILE 完整下载落盘）
  cancel RUN_ID
  rerun RUN_ID [--mode failed|all|all_no_cache] [--keep]
  rerun-job JOB_ID [--keep]                 重跑一个 job 及其下游（--keep 失败时保留工作区）
  dispatch list REPO [--ref REF]            列出仓库指定 ref 下的 workflow 及手动触发 inputs 定义
  dispatch REPO WORKFLOW [--ref REF] [-i key=value ...] [--request-id ID]

合并队列与自动 tag
  merge-queue list [REPO]                   合并队列：指定仓库队列，或省略 REPO 查看全部仓库汇总
  merge-queue add REPO PR | remove REPO PR  加入 / 移出合并队列（等同于给 PR 加上 / 去掉 label kiln:merge）
  merge-queue resolve-issues REPO PR [--dismiss]
                                            重试或标记关联 issue 异常已人工处理
  autotag list REPO [-n 50]                 自动打 tag 的记录：合并的 commit、PR、tag、状态和原因
  autotag retry REPO SHA                    重新处理失败或跳过的记录

配置（作用域：--account A 账号级；--repo owner/name 仓库级；再加 --env E 为 environment 级）
  scope list                                一览全部已安装账号、有配置的仓库与 environment 及其变量/secret 数量
  secret set NAME [作用域]                  值从标准输入读取
  secret list [作用域] | secret delete NAME [作用域]
  var set NAME VALUE [作用域] | var list [作用域] | var delete NAME [作用域]
  env set NAME (--account A | --repo R) [--ref PATTERN ...] [--publish-to owner/name ...]
  env list [--account A] | env delete NAME (--account A | --repo R)
  docker list [--account A]                 查看账号级 Docker Hub 连接状态与推送验证结果（别名 status）
  docker set --account A --username U --namespace NS [--ref P ...] [--keep-token]
                                            保存 Docker Hub 连接（token 仅从标准输入读取）
  docker delete --account A                 删除账号的 Docker Hub 连接字段（保留 docker-release）
  npm set --account A --scope @SCOPE [--registry URL]
                                            账号级 npm 配置，token 从标准输入读取；release.npm 发布到 @SCOPE/<name>
  npm list | npm delete --account A

弹性算力
  cloud status | enable | disable           查看弹性扩容状态、扩容策略与当月汇总，或启停全局开关
  cloud policy [set frugal|balanced|fast]   查看或切换全局弹性扩容策略（frugal / balanced / fast）
  cloud replay [--days 14] [--policies frugal,balanced,fast] [--idle 30,60,180]
                                            基于历史负载离线回放对比各策略的成本与延迟
  cloud provider list|get|create|update|rotate-credentials|enable|disable|test|delete
                                            管理云账号、凭据轮换与只读连通性诊断（运行 kiln cloud --help 查看详情）
  cloud oidc info|jwks|rotate               管理 Server 自托管 OIDC Issuer 与签名密钥
  cloud gcp import --from-gcloud [--dry-run] [...]
                                            从本机 gcloud 只读发现并以无密钥 WIF 幂等导入 GCP 云账号
  cloud template list|get|create|update|set-mode|delete
                                            管理弹性规格模板与扩容策略（off / missing_only / auto）
  cloud instance list|terminate             查看活跃 / 近期弹性实例并手动排空终止
  cloud disk list|delete                    查看缓存数据盘并手动删除闲置盘
  cloud usage [--month YYYY-MM]             查看月度用量明细与当月汇总

GitHub 请求
  outbox [--state dead|pending|done]        查看待发送 / 失败的 GitHub 请求
  outbox retry ID

本地
  lint [文件...]                            检查 .kiln/workflows/*.yml（不给文件时也检查 .kiln/merge.yml）
  runtime lock                              根据 workflow 和 go.mod、package.json 等生成 .kiln/runtimes.lock
                                            （monorepo 中可在 .kiln/runtimes.toml 的 [declarations] 指定声明文件）

全局参数：--json 以稳定 JSON 输出结果与结构化错误（适用于脚本与无终端环境）。
环境变量 KILN_SERVER、KILN_ADMIN_TOKEN 可以覆盖保存的配置。
`

// 退出码：0 成功，1 运行错误，2 用法错误，130 被信号中断。
const (
	exitOK          = 0
	exitError       = 1
	exitUsage       = 2
	exitInterrupted = 130
)

// usageError 表示命令行用法错误，退出码为 2。msg 为空表示说明已经输出过。
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usageErrorf(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

// command 是一个顶层命令，args 不含命令名本身。
type command func(ctx context.Context, args []string) error

// app 持有一次命令执行的输入输出和 CLI 配置位置。
type app struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	configPath     string
	// server 是 client() 加载配置后得到的 Server 地址，用于输出链接和命令提示。
	server     string
	jsonOutput bool
	gcloud     gcloudRunner
}

func newApp(stdin io.Reader, stdout, stderr io.Writer) *app {
	return &app{stdin: stdin, stdout: stdout, stderr: stderr, configPath: defaultConfigPath()}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run 执行 kiln 并返回退出码；所有清理都在这里通过 defer 完成。
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := newApp(stdin, stdout, stderr)
	return a.exitCode(ctx, a.execute(ctx, args))
}

func (a *app) commands() map[string]command {
	version := func(_ context.Context, args []string) error {
		if _, err := a.parse(newFlags("version"), args); err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{"ok": true, "version": buildinfo.Version()})
		}
		fmt.Fprintln(a.stdout, "kiln", buildinfo.Version())
		return nil
	}
	help := func(context.Context, []string) error {
		fmt.Fprint(a.stdout, usage)
		return nil
	}
	return map[string]command{
		"login":       a.login,
		"status":      a.statusCmd,
		"overview":    a.statusCmd,
		"ops":         a.opsCmd,
		"admin":       a.admin,
		"runner":      a.runner,
		"repo":        a.repo,
		"cache":       a.cache,
		"runs":        a.runs,
		"run":         a.showRun,
		"job":         a.jobCmd,
		"logs":        a.logs,
		"cancel":      a.cancel,
		"rerun":       a.rerun,
		"rerun-job":   a.rerunJob,
		"dispatch":    a.dispatch,
		"merge-queue": a.mergeQueue,
		"autotag":     a.autotag,
		"scope":       a.scopeCmd,
		"secret":      a.secret,
		"var":         a.variable,
		"env":         a.environment,
		"docker":      a.dockerCmd,
		"npm":         a.npmCmd,
		"cloud":       a.cloudCmd,
		"outbox":      a.outbox,
		"lint":        a.lint,
		"runtime":     a.runtime,
		"version":     version,
		"--version":   version,
		"-v":          version,
		"help":        help,
		"--help":      help,
		"-h":          help,
	}
}

func (a *app) execute(ctx context.Context, args []string) error {
	filtered, err := a.consumeLeadingJSON(args)
	if err != nil {
		return err
	}
	if len(filtered) == 0 {
		if a.jsonOutput {
			return &cliError{
				Code:      "usage_error",
				Message:   "缺少命令",
				NextSteps: []string{"运行 kiln --help 查看用法"},
				ExitCode:  exitUsage,
			}
		}
		fmt.Fprint(a.stderr, usage)
		return &usageError{}
	}
	cmd, ok := a.commands()[filtered[0]]
	if !ok {
		return usageErrorf("未知的命令 %s\n运行 kiln help 查看用法", filtered[0])
	}
	return cmd(ctx, filtered[1:])
}

// exitCode 输出错误并把它映射为退出码。
func (a *app) exitCode(ctx context.Context, err error) int {
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return exitOK
	}
	if a.jsonOutput {
		ce := toCLIError(ctx, err)
		if ce.JSONPayload != nil {
			_ = a.writeJSON(ce.JSONPayload)
			return ce.ExitCode
		}
		_ = a.writeJSON(jsonErrorEnvelope{
			OK:         false,
			ErrorCode:  ce.Code,
			Message:    ce.Message,
			Candidates: ce.Candidates,
			NextSteps:  ce.NextSteps,
			Retryable:  ce.Retryable,
			Details:    ce.Details,
		})
		return ce.ExitCode
	}
	if ctx.Err() != nil {
		fmt.Fprintln(a.stderr, "已中断")
		return exitInterrupted
	}
	if ue, ok := errors.AsType[*usageError](err); ok {
		if ue.msg != "" {
			fmt.Fprintf(a.stderr, "错误：%s\n", ue.msg)
		}
		return exitUsage
	}
	if ce, ok := errors.AsType[*cliError](err); ok {
		if ce.Message != "" {
			fmt.Fprintf(a.stderr, "错误：%s\n", ce.Message)
		}
		if ce.ExitCode != 0 {
			return ce.ExitCode
		}
		return exitError
	}
	fmt.Fprintf(a.stderr, "错误：%s\n", formatError(err))
	return exitError
}

// formatError 把 Server 返回的 connect 错误显示为“消息（错误码）”，并保留外层添加的上下文。
func formatError(err error) string {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return err.Error()
	}
	msg := ce.Message()
	if msg == "" {
		msg = "请求失败"
	}
	detail := fmt.Sprintf("%s（%s）", msg, ce.Code())
	if prefix, found := strings.CutSuffix(err.Error(), ce.Error()); found {
		return prefix + detail
	}
	return detail
}
