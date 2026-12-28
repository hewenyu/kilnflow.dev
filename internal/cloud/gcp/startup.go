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

func buildLinuxStartupScript(spec cloud.CreateSpec, tpl TemplateConfig, runnerName string, args []string) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n")
	b.WriteString("export KILN_SERVER=" + bashQuote(spec.ServerURL) + "\n")
	b.WriteString("export KILN_ENROLL_TOKEN=" + bashQuote(spec.EnrollToken) + "\n")
	b.WriteString("export KILN_RUNNER_NAME=" + bashQuote(runnerName) + "\n")
	if extra := strings.TrimSpace(tpl.StartupExtra); extra != "" {
		b.WriteString(extra + "\n")
	}
	if tpl.RunnerDownloadURL != "" {
		b.WriteString("if ! command -v kiln-runner >/dev/null 2>&1; then\n")
		b.WriteString("  tmp_bin=\"$(mktemp /tmp/kiln-runner.XXXXXX)\"\n")
		b.WriteString("  curl -fsSL " + bashQuote(tpl.RunnerDownloadURL) + " -o \"$tmp_bin\"\n")
		b.WriteString("  chmod +x \"$tmp_bin\"\n")
		b.WriteString("  mv \"$tmp_bin\" /usr/local/bin/kiln-runner\n")
		b.WriteString("fi\n")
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
	if extra := strings.TrimSpace(tpl.StartupExtra); extra != "" {
		b.WriteString(extra + "\n")
	}
	if tpl.RunnerDownloadURL != "" {
		b.WriteString("if (-not (Get-Command kiln-runner -ErrorAction SilentlyContinue)) {\n")
		b.WriteString("  $runnerDir = 'C:\\Program Files\\Kiln'\n")
		b.WriteString("  New-Item -ItemType Directory -Force -Path $runnerDir | Out-Null\n")
		b.WriteString("  $runnerPath = Join-Path $runnerDir 'kiln-runner.exe'\n")
		b.WriteString("  Invoke-WebRequest -UseBasicParsing -Uri " + psQuote(tpl.RunnerDownloadURL) + " -OutFile $runnerPath\n")
		b.WriteString("  $env:PATH = \"$runnerDir;$env:PATH\"\n")
		b.WriteString("}\n")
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
