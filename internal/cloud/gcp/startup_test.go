package gcp

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

func TestWindowsStartupScript(t *testing.T) {
	t.Parallel()

	tpl, err := ParseTemplateConfig([]byte(`{
		"machine_type": "e2-standard-4",
		"image": "projects/p/global/images/family/kiln-win",
		"zones": ["us-central1-a"],
		"runner_download_url": "https://downloads.example.com/kiln-runner.exe",
		"startup_extra": "Write-Host 'booting'"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	key, script := buildStartupScript(cloud.CreateSpec{
		Name:        "kiln-win-1",
		Platform:    "windows/amd64",
		ServerURL:   "https://ci.example.com",
		EnrollToken: "win'tok$1",
		RunnerName:  "win-runner-1",
	}, tpl)

	if key != "windows-startup-script-ps1" {
		t.Fatalf("metadata key = %q，期望 windows-startup-script-ps1", key)
	}
	for _, wantSub := range []string{
		"$env:KILN_SERVER = 'https://ci.example.com'",
		"$env:KILN_ENROLL_TOKEN = 'win''tok$1'",
		"$env:KILN_RUNNER_NAME = 'win-runner-1'",
		"Write-Host 'booting'",
		"Invoke-WebRequest -UseBasicParsing -Uri 'https://downloads.example.com/kiln-runner.exe'",
		"& kiln-runner run-ephemeral --cloud-metadata gcp --poweroff-on-exit",
	} {
		if !strings.Contains(script, wantSub) {
			t.Errorf("Windows startup script 缺少 %q：\n%s", wantSub, script)
		}
	}
	if strings.Contains(script, "--token") {
		t.Fatalf("不应通过命令行参数传递令牌：\n%s", script)
	}
}

func TestCacheDiskStartupScriptsLinuxAndWindows(t *testing.T) {
	t.Parallel()

	tpl, err := ParseTemplateConfig([]byte(`{
		"machine_type": "e2-standard-4",
		"image": "img",
		"zones": ["us-central1-a"],
		"runner_download_url": "https://downloads.example.com/kiln-runner",
		"startup_extra": "# EXTRA_HOOK_MARKER"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	tplNoDownload, err := ParseTemplateConfig([]byte(`{
		"machine_type": "e2-standard-4",
		"image": "img",
		"zones": ["us-central1-a"],
		"startup_extra": "# EXTRA_HOOK_MARKER"
	}`))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("无缓存盘时不注入挂盘引导", func(t *testing.T) {
		t.Parallel()
		_, linuxScript := buildStartupScript(cloud.CreateSpec{Name: "vm", Platform: "linux/amd64"}, tpl)
		if strings.Contains(linuxScript, "KILN_CACHE_DIR") || strings.Contains(linuxScript, "prepare-cache-disk") {
			t.Fatalf("未启用缓存盘不应注入 Linux 缓存盘引导")
		}
		_, winScript := buildStartupScript(cloud.CreateSpec{Name: "vm", Platform: "windows/amd64"}, tpl)
		if strings.Contains(winScript, "KILN_CACHE_DIR") || strings.Contains(winScript, "prepare-cache-disk") {
			t.Fatalf("未启用缓存盘不应注入 Windows 缓存盘引导")
		}
	})

	t.Run("Linux 极简引导在 startup_extra 之前调用 prepare-cache-disk 且 bash 语法与行为正确", func(t *testing.T) {
		t.Parallel()
		key, script := buildStartupScript(cloud.CreateSpec{
			Name:        "vm-linux",
			Platform:    "linux/amd64",
			ServerURL:   "https://ci.example.com",
			EnrollToken: "tok",
			CacheDisk:   &cloud.CacheDiskAttachment{Name: "kiln-cache-1", SizeGB: 100},
		}, tpl)
		if key != linuxStartupMetadataKey {
			t.Fatalf("metadata key = %q", key)
		}
		prepIdx := strings.Index(script, "kiln-runner prepare-cache-disk --cloud gcp --device-name 'kiln-cache' --size-gb 100")
		extraIdx := strings.Index(script, "# EXTRA_HOOK_MARKER")
		if prepIdx < 0 || extraIdx < 0 || prepIdx >= extraIdx {
			t.Fatalf("缓存盘引导必须位于 startup_extra 之前：prepIdx=%d extraIdx=%d\n%s", prepIdx, extraIdx, script)
		}
		for _, want := range []string{
			"kiln-runner prepare-cache-disk -h >/dev/null 2>&1",
			"curl -fsSL 'https://downloads.example.com/kiln-runner' -o \"$tmp_bin\" && chmod +x \"$tmp_bin\" && mkdir -p /usr/local/bin && mv \"$tmp_bin\" /usr/local/bin/kiln-runner",
			`export KILN_CACHE_DIR="$cache_dir"`,
			"exec kiln-runner run-ephemeral",
		} {
			if !strings.Contains(script, want) {
				t.Errorf("Linux 缓存盘引导缺少 %q：\n%s", want, script)
			}
		}
		for _, removed := range []string{"mkfs.ext4", "e2fsck", "python3", "daemon.json"} {
			if strings.Contains(script, removed) {
				t.Errorf("Linux 引导脚本不应再内嵌手拼逻辑 %q", removed)
			}
		}

		if bashPath, err := exec.LookPath("bash"); err == nil {
			cmd := exec.CommandContext(t.Context(), bashPath, "-n")
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("Linux startup script bash -n 语法检查失败：%v\n%s", err, out)
			}
			assertLinuxBootstrapBehavior(t, bashPath, tplNoDownload)
		}
	})

	t.Run("Windows 极简引导在 startup_extra 之前调用 prepare-cache-disk 且不含手拼磁盘逻辑", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			disk        *cloud.CacheDiskAttachment
			cfg         TemplateConfig
			wantContain []string
			wantAbsent  []string
		}{
			{
				name: "指定精确容量并配置 runner_download_url",
				disk: &cloud.CacheDiskAttachment{Name: "kiln-cache-win-1", SizeGB: 150},
				cfg:  tpl,
				wantContain: []string{
					"$kilnHasPrepare = $false",
					"& kiln-runner prepare-cache-disk -h *> $null",
					"finally { $ErrorActionPreference = $prevEAP }",
					"if (-not $kilnHasRunner -or -not $kilnHasPrepare)",
					"Invoke-WebRequest -UseBasicParsing -Uri 'https://downloads.example.com/kiln-runner'",
					"& kiln-runner prepare-cache-disk --cloud gcp --device-name 'kiln-cache' --size-gb 150",
					"$env:KILN_CACHE_DIR = $cacheDir",
					"Write-Warning 'kiln: kiln-runner does not support prepare-cache-disk, falling back to boot disk'",
				},
				wantAbsent: []string{
					"Get-Disk",
					"Clear-Disk",
					"Invoke-RestMethod",
					"Format-Volume",
				},
			},
			{
				name: "自定义 deviceName、未指定容量且未配下载地址",
				disk: &cloud.CacheDiskAttachment{Name: "kiln-cache-win-2", DeviceName: "custom-cache"},
				cfg:  tplNoDownload,
				wantContain: []string{
					"& kiln-runner prepare-cache-disk -h *> $null",
					"& kiln-runner prepare-cache-disk --cloud gcp --device-name 'custom-cache'",
					"Write-Warning 'kiln: kiln-runner does not support prepare-cache-disk, falling back to boot disk'",
				},
				wantAbsent: []string{
					"--size-gb",
					"Invoke-WebRequest",
					"Get-Disk",
					"Invoke-RestMethod",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				key, script := buildStartupScript(cloud.CreateSpec{
					Name:        "vm-win",
					Platform:    "windows/amd64",
					ServerURL:   "https://ci.example.com",
					EnrollToken: "tok",
					CacheDisk:   tc.disk,
				}, tc.cfg)
				if key != windowsStartupMetadataKey {
					t.Fatalf("metadata key = %q", key)
				}
				prepIdx := strings.Index(script, "prepare-cache-disk --cloud gcp")
				extraIdx := strings.Index(script, "# EXTRA_HOOK_MARKER")
				if prepIdx < 0 || extraIdx < 0 || prepIdx >= extraIdx {
					t.Fatalf("Windows 引导必须位于 startup_extra 之前：prepIdx=%d extraIdx=%d", prepIdx, extraIdx)
				}
				for _, want := range tc.wantContain {
					if !strings.Contains(script, want) {
						t.Errorf("Windows 引导缺少 %q：\n%s", want, script)
					}
				}
				for _, forbidden := range tc.wantAbsent {
					if strings.Contains(script, forbidden) {
						t.Errorf("Windows 引导不应包含 %q：\n%s", forbidden, script)
					}
				}
			})
		}
	})
}

func assertLinuxBootstrapBehavior(t *testing.T, bashPath string, tplNoDownload TemplateConfig) {
	t.Helper()

	t.Run("新版 kiln-runner 导出 KILN_CACHE_DIR 并传入 run-ephemeral", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		logFile := filepath.Join(tmp, "run.log")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		stub := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "prepare-cache-disk" ]; then
  if [ "${2:-}" = "-h" ]; then exit 0; fi
  echo "/var/lib/kiln-cache/kiln"
  exit 0
fi
printf 'CACHE=%%s ARGS=%%s\n' "${KILN_CACHE_DIR:-}" "$*" > %s
`, bashQuote(logFile))
		if err := os.WriteFile(filepath.Join(binDir, "kiln-runner"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		_, script := buildStartupScript(cloud.CreateSpec{
			Name:        "vm-new",
			Platform:    "linux/amd64",
			ServerURL:   "https://ci.example.com",
			EnrollToken: "tok",
			CacheDisk:   &cloud.CacheDiskAttachment{Name: "d1", SizeGB: 80},
		}, tplNoDownload)
		cmd := exec.CommandContext(t.Context(), bashPath, "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("执行 Linux 引导失败：%v\n%s", err, out)
		}
		got, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), "CACHE=/var/lib/kiln-cache/kiln ") {
			t.Fatalf("未导出 KILN_CACHE_DIR：%s", got)
		}
	})

	t.Run("旧版 kiln-runner 且未配下载地址时告警降级系统盘并正常启动", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		logFile := filepath.Join(tmp, "run.log")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		stub := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = "prepare-cache-disk" ]; then
  echo "未知的命令 prepare-cache-disk" >&2
  exit 2
fi
printf 'CACHE=%%s ARGS=%%s\n' "${KILN_CACHE_DIR:-}" "$*" > %s
`, bashQuote(logFile))
		if err := os.WriteFile(filepath.Join(binDir, "kiln-runner"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		_, script := buildStartupScript(cloud.CreateSpec{
			Name:        "vm-old",
			Platform:    "linux/amd64",
			ServerURL:   "https://ci.example.com",
			EnrollToken: "tok",
			CacheDisk:   &cloud.CacheDiskAttachment{Name: "d1", SizeGB: 80},
		}, tplNoDownload)
		cmd := exec.CommandContext(t.Context(), bashPath, "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("旧版 runner 应安全降级而不阻断启动：%v\n%s", err, out)
		}
		if !strings.Contains(string(out), "does not support prepare-cache-disk") {
			t.Fatalf("缺少降级告警：%s", out)
		}
		got, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(got), "CACHE= ARGS=run-ephemeral") {
			t.Fatalf("降级后应留空 KILN_CACHE_DIR 并启动 run-ephemeral：%s", got)
		}
	})
}
