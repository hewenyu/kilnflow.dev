package runner

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

const (
	// hostStopGrace 是取消 step 时，从 SIGTERM 到 SIGKILL 的等待时间。
	hostStopGrace = 10 * time.Second
	// noNetworkProxy 是关闭网络时注入的代理地址（discard 端口，连接会立即失败）。
	noNetworkProxy = "http://127.0.0.1:9"
)

// hostExec 直接在宿主机上以 Runner 的用户执行 step。
type hostExec struct {
	d               *attemptDirs
	extraPath       []string
	network         bool          // job 的 network；为 false 时注入不可用的代理
	proxy           ProxySettings // network: true 时注入的代理（[proxy.host]）
	git             *hostGit
	peakMemoryBytes int64
}

func (h *hostExec) workspace() string                       { return h.d.ws }
func (h *hostExec) home() string                            { return h.d.home }
func (h *hostExec) tmp() string                             { return h.d.tmp }
func (h *hostExec) rtMount(_, hostDir string) string        { return hostDir }
func (h *hostExec) toolcacheMount(_, hostDir string) string { return hostDir }
func (h *hostExec) cacheDomain() string                     { return cacheDomainHost }
func (h *hostExec) pathListSep() string                     { return hostPathListSep() }
func (h *hostExec) basePath() string                        { return hostBasePath(h.extraPath) }

// jobEnv 设置宿主机上的 locale、用户和 shell；开启网络时加入 [proxy.host] 的代理。
func (h *hostExec) jobEnv(env map[string]string) {
	applyHostOSJobEnv(env, h.d)
	if h.network {
		h.proxy.apply(env)
	}
}

// lockEnv 在关闭网络时让常见工具的代理指向不可用的地址：放在 workflow env 之后，workflow 不能恢复外网访问。
func (h *hostExec) lockEnv(env map[string]string) {
	if !h.network {
		blockNetworkEnv(env)
	}
}

// useGit 让 step 中的 git 直接使用宿主机上的 socket 和 kiln-runner；git exec 镜像按每个 step 的 PATH 中的 git 建（hostGit）。
// 通道没能打开时 helper 只说明原因。
func (h *hostExec) useGit(_ context.Context, p gitPlan, log *runnerkit.LogShipper) error {
	base := gitAccess{scope: p.scope, helper: gitHelperCmd(p.exe), socket: p.sock}
	if p.unavailable != "" {
		base = gitAccess{scope: p.scope, helper: gitRefusingHelper("Kiln 的 git 凭据通道不可用（" + p.unavailable + "）")}
		log.Printf("Kiln 的 git 凭据通道不可用（%s）：step 中的 git 访问私有仓库时会失败", p.unavailable)
	}
	h.git = newHostGit(base, h.d.root, p.exe)
	return nil
}

// gitAccess 的 workDir 是 step 的 working-directory（相对工作区）：step 的 shell 在那里按 PATH 找 git，这里同样。不合法时
// 不建镜像（run 随后以同一个原因失败）。
func (h *hostExec) gitAccess(ctx context.Context, env map[string]string, workDir string, log *runnerkit.LogShipper) *gitAccess {
	if h.git == nil {
		return nil
	}
	if checkWorkDir(h.d.ws, workDir) != nil {
		a := h.git.base
		return &a
	}
	return h.git.access(ctx, env, filepath.Join(h.d.ws, filepath.FromSlash(workDir)), log)
}

func (h *hostExec) prepare(context.Context, *runnerkit.LogShipper) error { return nil }
func (h *hostExec) destroy(context.Context)                              {}
func (h *hostExec) stats() execStats                                     { return execStats{peakMemoryBytes: h.peakMemoryBytes} }

// joinRaw 用分隔符拼接 dir 和 rel，不做词法规整（filepath.Join 会 Clean，在文件系统解析符号链接之前就消掉 ..）：用于要与
// 另一个进程（shell、git、libcurl）按同样的字节打开同一个文件的路径——PATH 项、NETRC、HOME、git --exec-path 的输出——由
// 文件系统按原顺序解析符号链接、缺失的组件和 ..。dir 为空时原样返回 rel（相对本进程的当前目录）。
func joinRaw(dir, rel string) string {
	if dir == "" {
		return rel
	}
	return dir + string(filepath.Separator) + rel
}

func lookupEnvMap(env map[string]string, key string) (string, bool) {
	if v, ok := env[key]; ok {
		return v, true
	}
	if runtime.GOOS == "windows" {
		for k, v := range env {
			if strings.EqualFold(k, key) {
				return v, true
			}
		}
	}
	return "", false
}

func resolveStepExe(exe, shell string, env map[string]string, dir string) string {
	if pathEnv, ok := lookupEnvMap(env, "PATH"); ok {
		resolved := lookPathIn(exe, pathEnv, dir)
		if resolved != exe {
			return resolved
		}
		if runtime.GOOS == "windows" {
			switch {
			case (shell == "" || shell == "pwsh") && exe == "pwsh":
				if fb := lookPathIn("powershell", pathEnv, dir); fb != "powershell" {
					return fb
				}
				return "powershell"
			case shell == "python" && exe == "python":
				if fb := lookPathIn("python3", pathEnv, dir); fb != "python3" {
					return fb
				}
			}
		}
		return resolved
	}
	if runtime.GOOS == "windows" {
		switch {
		case (shell == "" || shell == "pwsh") && exe == "pwsh":
			if _, err := exec.LookPath("pwsh"); err != nil {
				return "powershell"
			}
		case shell == "python" && exe == "python":
			if _, err := exec.LookPath("python"); err != nil {
				if _, err := exec.LookPath("python3"); err == nil {
					return "python3"
				}
			}
		}
	}
	return exe
}

func (h *hostExec) run(ctx context.Context, s stepSpec, out io.Writer) (int, error) {
	scriptName, scriptContent := prepareStepScript(s.shell, s.script, s.index, false, runtime.GOOS)
	file := filepath.Join(h.d.tmp, scriptName)
	if err := os.WriteFile(file, scriptContent, 0o700); err != nil {
		return -1, err
	}
	defer func() { _ = os.Remove(file) }() // 整个 attempt 目录最后会删除
	argv, err := shellCommand(s.shell, file, false)
	if err != nil {
		return -1, err
	}
	if err := checkWorkDir(h.d.ws, s.workDir); err != nil {
		return -1, err
	}
	dir := filepath.Join(h.d.ws, filepath.FromSlash(s.workDir))
	argv[0] = resolveStepExe(argv[0], s.shell, s.env, dir)
	code, peak, err := runStepCmd(ctx, argv, dir, envList(s.env), out)
	if peak > h.peakMemoryBytes {
		h.peakMemoryBytes = peak
	}
	return code, err
}
