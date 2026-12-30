package gcp

import (
	"cmp"
	"strconv"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

const (
	linuxStartupMetadataKey   = "startup-script"
	windowsStartupMetadataKey = "windows-startup-script-ps1"
)

func isWindowsPlatform(platform string) bool {
	p := strings.ToLower(strings.TrimSpace(platform))
	return p == "windows" || strings.HasPrefix(p, "windows/")
}

func buildStartupScript(spec cloud.CreateSpec, tpl TemplateConfig) (metadataKey, script string) {
	runnerName := cmp.Or(spec.RunnerName, spec.Name)
	args := ephemeralRunnerArgs(spec)
	if isWindowsPlatform(spec.Platform) {
		return windowsStartupMetadataKey, buildWindowsStartupScript(spec, tpl, runnerName, args)
	}
	return linuxStartupMetadataKey, buildLinuxStartupScript(spec, tpl, runnerName, args)
}

func ephemeralRunnerArgs(spec cloud.CreateSpec) []string {
	args := []string{"run-ephemeral", "--cloud-metadata", "gcp", "--poweroff-on-exit"}
	if spec.IdleTimeoutSeconds > 0 {
		args = append(args, "--idle-timeout", strconv.Itoa(spec.IdleTimeoutSeconds)+"s")
	}
	if spec.FirstIdleTimeoutSeconds > 0 {
		args = append(args, "--first-idle-timeout", strconv.Itoa(spec.FirstIdleTimeoutSeconds)+"s")
	}
	if spec.MaxLifetimeSeconds > 0 {
		args = append(args, "--max-lifetime", strconv.Itoa(spec.MaxLifetimeSeconds)+"s")
	}
	return args
}

func prepareCacheDiskArgs(disk *cloud.CacheDiskAttachment, quote func(string) string) string {
	args := []string{"prepare-cache-disk", "--cloud", "gcp", "--device-name", quote(effectiveCacheDeviceName(disk))}
	if disk != nil && disk.SizeGB > 0 {
		args = append(args, "--size-gb", strconv.FormatInt(disk.SizeGB, 10))
	}
	return strings.Join(args, " ")
}

func buildLinuxStartupScript(spec cloud.CreateSpec, tpl TemplateConfig, runnerName string, args []string) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n")
	b.WriteString("export KILN_SERVER=" + bashQuote(spec.ServerURL) + "\n")
	b.WriteString("export KILN_ENROLL_TOKEN=" + bashQuote(spec.EnrollToken) + "\n")
	b.WriteString("export KILN_RUNNER_NAME=" + bashQuote(runnerName) + "\n")
	if tpl.RunnerDownloadURL != "" {
		dl := bashQuote(tpl.RunnerDownloadURL)
		b.WriteString("if ! command -v kiln-runner >/dev/null 2>&1; then\n")
		b.WriteString("  tmp_bin=\"$(mktemp /tmp/kiln-runner.XXXXXX)\"\n")
		b.WriteString("  curl -fsSL " + dl + " -o \"$tmp_bin\"\n")
		b.WriteString("  chmod +x \"$tmp_bin\"\n")
		b.WriteString("  mkdir -p /usr/local/bin\n")
		b.WriteString("  mv \"$tmp_bin\" /usr/local/bin/kiln-runner\n")
		b.WriteString("  export PATH=\"/usr/local/bin:$PATH\"\n")
		if spec.CacheDisk != nil {
			b.WriteString("elif ! kiln-runner prepare-cache-disk -h >/dev/null 2>&1; then\n")
			b.WriteString("  tmp_bin=\"$(mktemp /tmp/kiln-runner.XXXXXX)\"\n")
			b.WriteString("  if curl -fsSL " + dl + " -o \"$tmp_bin\" && chmod +x \"$tmp_bin\" && mkdir -p /usr/local/bin && mv \"$tmp_bin\" /usr/local/bin/kiln-runner; then\n")
			b.WriteString("    export PATH=\"/usr/local/bin:$PATH\"\n")
			b.WriteString("  else\n")
			b.WriteString("    rm -f \"$tmp_bin\"\n")
			b.WriteString("    echo 'kiln: warning: failed to update kiln-runner for cache disk support, falling back to boot disk' >&2\n")
			b.WriteString("  fi\n")
		}
		b.WriteString("fi\n")
	}
	if spec.CacheDisk != nil {
		b.WriteString("if kiln-runner prepare-cache-disk -h >/dev/null 2>&1; then\n")
		b.WriteString("  if cache_dir=\"$(kiln-runner " + prepareCacheDiskArgs(spec.CacheDisk, bashQuote) + ")\" && [ -n \"$cache_dir\" ]; then\n")
		b.WriteString("    export KILN_CACHE_DIR=\"$cache_dir\"\n")
		b.WriteString("  fi\n")
		b.WriteString("else\n")
		b.WriteString("  echo 'kiln: warning: kiln-runner does not support prepare-cache-disk, falling back to boot disk' >&2\n")
		b.WriteString("fi\n")
	}
	if extra := strings.TrimSpace(tpl.StartupExtra); extra != "" {
		b.WriteString(extra + "\n")
	}
	b.WriteString("exec kiln-runner " + strings.Join(args, " ") + "\n")
	return b.String()
}

func buildWindowsStartupScript(spec cloud.CreateSpec, tpl TemplateConfig, runnerName string, args []string) string {
	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Stop'\n")
	b.WriteString("$env:KILN_SERVER = " + psQuote(spec.ServerURL) + "\n")
	b.WriteString("$env:KILN_ENROLL_TOKEN = " + psQuote(spec.EnrollToken) + "\n")
	b.WriteString("$env:KILN_RUNNER_NAME = " + psQuote(runnerName) + "\n")
	if spec.CacheDisk != nil {
		b.WriteString("$kilnHasPrepare = $false\n")
		b.WriteString("$kilnHasRunner = $null -ne (Get-Command kiln-runner -ErrorAction SilentlyContinue)\n")
		b.WriteString("if ($kilnHasRunner) {\n")
		b.WriteString("  $prevEAP = $ErrorActionPreference\n")
		b.WriteString("  try {\n")
		b.WriteString("    $ErrorActionPreference = 'Continue'\n")
		b.WriteString("    & kiln-runner prepare-cache-disk -h *> $null\n")
		b.WriteString("    $kilnHasPrepare = ($LASTEXITCODE -eq 0)\n")
		b.WriteString("  } finally { $ErrorActionPreference = $prevEAP }\n")
		b.WriteString("}\n")
	}
	if tpl.RunnerDownloadURL != "" {
		dl := psQuote(tpl.RunnerDownloadURL)
		if spec.CacheDisk != nil {
			b.WriteString("if (-not $kilnHasRunner -or -not $kilnHasPrepare) {\n")
			b.WriteString("  $runnerDir = 'C:\\Program Files\\Kiln'\n")
			b.WriteString("  New-Item -ItemType Directory -Force -Path $runnerDir | Out-Null\n")
			b.WriteString("  $runnerPath = Join-Path $runnerDir 'kiln-runner.exe'\n")
			b.WriteString("  $tmpPath = \"$runnerPath.tmp\"\n")
			b.WriteString("  try {\n")
			b.WriteString("    Invoke-WebRequest -UseBasicParsing -Uri " + dl + " -OutFile $tmpPath\n")
			b.WriteString("    Move-Item -Force -Path $tmpPath -Destination $runnerPath\n")
			b.WriteString("    $env:PATH = \"$runnerDir;$env:PATH\"\n")
			b.WriteString("    $prevEAP = $ErrorActionPreference\n")
			b.WriteString("    try {\n")
			b.WriteString("      $ErrorActionPreference = 'Continue'\n")
			b.WriteString("      & kiln-runner prepare-cache-disk -h *> $null\n")
			b.WriteString("      $kilnHasPrepare = ($LASTEXITCODE -eq 0)\n")
			b.WriteString("    } finally { $ErrorActionPreference = $prevEAP }\n")
			b.WriteString("  } catch {\n")
			b.WriteString("    Remove-Item -Force -Path $tmpPath -ErrorAction SilentlyContinue\n")
			b.WriteString("    if (-not $kilnHasRunner) { throw }\n")
			b.WriteString("    Write-Warning ('kiln: failed to update kiln-runner for cache disk support, falling back to boot disk: ' + $_.Exception.Message)\n")
			b.WriteString("  }\n")
			b.WriteString("}\n")
		} else {
			b.WriteString("if (-not (Get-Command kiln-runner -ErrorAction SilentlyContinue)) {\n")
			b.WriteString("  $runnerDir = 'C:\\Program Files\\Kiln'\n")
			b.WriteString("  New-Item -ItemType Directory -Force -Path $runnerDir | Out-Null\n")
			b.WriteString("  $runnerPath = Join-Path $runnerDir 'kiln-runner.exe'\n")
			b.WriteString("  Invoke-WebRequest -UseBasicParsing -Uri " + dl + " -OutFile $runnerPath\n")
			b.WriteString("  $env:PATH = \"$runnerDir;$env:PATH\"\n")
			b.WriteString("}\n")
		}
	}
	if spec.CacheDisk != nil {
		b.WriteString("if ($kilnHasPrepare) {\n")
		b.WriteString("  $prevEAP = $ErrorActionPreference\n")
		b.WriteString("  try {\n")
		b.WriteString("    $ErrorActionPreference = 'Continue'\n")
		b.WriteString("    $cacheDir = (& kiln-runner " + prepareCacheDiskArgs(spec.CacheDisk, psQuote) + " | Out-String).Trim()\n")
		b.WriteString("    $prepareExit = $LASTEXITCODE\n")
		b.WriteString("  } finally { $ErrorActionPreference = $prevEAP }\n")
		b.WriteString("  if ($prepareExit -eq 0 -and $cacheDir) { $env:KILN_CACHE_DIR = $cacheDir }\n")
		b.WriteString("} else {\n")
		b.WriteString("  Write-Warning 'kiln: kiln-runner does not support prepare-cache-disk, falling back to boot disk'\n")
		b.WriteString("}\n")
	}
	if extra := strings.TrimSpace(tpl.StartupExtra); extra != "" {
		b.WriteString(extra + "\n")
	}
	b.WriteString("& kiln-runner " + strings.Join(args, " ") + "\n")
	return b.String()
}

func bashQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func effectiveCacheDeviceName(disk *cloud.CacheDiskAttachment) string {
	if disk == nil {
		return cloud.DefaultCacheDiskDeviceName
	}
	return cmp.Or(strings.TrimSpace(disk.DeviceName), cloud.DefaultCacheDiskDeviceName)
}
