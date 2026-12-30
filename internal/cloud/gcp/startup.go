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
	linuxCacheMountDir        = "/var/lib/kiln-cache"
	linuxCacheDir             = "/var/lib/kiln-cache/kiln"
	linuxDockerRootDir        = "/var/lib/kiln-cache/docker"
	linuxDockerDaemonJSON     = "/etc/docker/daemon.json"
	linuxCacheDiskLabel       = "kiln-cache"
	windowsCacheDiskLabel     = "KILN-CACHE"
	cacheDiskWaitSeconds      = 30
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
	if spec.CacheDisk != nil {
		writeLinuxCacheDiskSetup(&b, effectiveCacheDeviceName(spec.CacheDisk))
	}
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
	if spec.CacheDisk != nil {
		writeWindowsCacheDiskSetup(&b, spec.CacheDisk)
	}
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

func effectiveCacheDeviceName(disk *cloud.CacheDiskAttachment) string {
	if disk == nil {
		return cloud.DefaultCacheDiskDeviceName
	}
	return cmp.Or(strings.TrimSpace(disk.DeviceName), cloud.DefaultCacheDiskDeviceName)
}

func writeLinuxCacheDiskSetup(b *strings.Builder, deviceName string) {
	devPath := "/dev/disk/by-id/google-" + deviceName
	waitSec := strconv.Itoa(cacheDiskWaitSeconds)
	b.WriteString("kiln_docker_daemon_json_ready() {\n")
	b.WriteString("  local daemon_json=\"$1\"\n")
	b.WriteString("  local docker_root=\"$2\"\n")
	b.WriteString("  [ -s \"$daemon_json\" ] || return 1\n")
	b.WriteString("  if command -v python3 >/dev/null 2>&1; then\n")
	b.WriteString("    python3 - \"$daemon_json\" \"$docker_root\" <<'PYEOF'\n")
	b.WriteString("import json, sys\n")
	b.WriteString("try:\n")
	b.WriteString("    with open(sys.argv[1], 'r', encoding='utf-8') as f:\n")
	b.WriteString("        data = json.load(f)\n")
	b.WriteString("except Exception:\n")
	b.WriteString("    sys.exit(1)\n")
	b.WriteString("sys.exit(0 if isinstance(data, dict) and data.get('data-root') == sys.argv[2] else 1)\n")
	b.WriteString("PYEOF\n")
	b.WriteString("  elif command -v jq >/dev/null 2>&1; then\n")
	b.WriteString("    jq -e --arg root \"$docker_root\" 'type == \"object\" and .[\"data-root\"] == $root' \"$daemon_json\" >/dev/null 2>&1\n")
	b.WriteString("  else\n")
	b.WriteString("    return 1\n")
	b.WriteString("  fi\n")
	b.WriteString("}\n")
	b.WriteString("kiln_merge_docker_daemon_json() {\n")
	b.WriteString("  local daemon_json=\"$1\"\n")
	b.WriteString("  local docker_root=\"$2\"\n")
	b.WriteString("  if command -v python3 >/dev/null 2>&1; then\n")
	b.WriteString("    python3 - \"$daemon_json\" \"$docker_root\" <<'PYEOF'\n")
	b.WriteString("import json, os, sys, tempfile\n")
	b.WriteString("path, root = sys.argv[1], sys.argv[2]\n")
	b.WriteString("data = {}\n")
	b.WriteString("if os.path.exists(path):\n")
	b.WriteString("    try:\n")
	b.WriteString("        with open(path, 'r', encoding='utf-8') as f:\n")
	b.WriteString("            loaded = json.load(f)\n")
	b.WriteString("        if isinstance(loaded, dict):\n")
	b.WriteString("            data = loaded\n")
	b.WriteString("    except Exception:\n")
	b.WriteString("        data = {}\n")
	b.WriteString("data['data-root'] = root\n")
	b.WriteString("parent = os.path.dirname(path) or '.'\n")
	b.WriteString("fd, tmp = tempfile.mkstemp(prefix='.daemon.json.', dir=parent)\n")
	b.WriteString("try:\n")
	b.WriteString("    with os.fdopen(fd, 'w', encoding='utf-8') as f:\n")
	b.WriteString("        json.dump(data, f, indent=2)\n")
	b.WriteString("        f.write('\\n')\n")
	b.WriteString("    os.chmod(tmp, 0o644)\n")
	b.WriteString("    os.replace(tmp, path)\n")
	b.WriteString("except Exception:\n")
	b.WriteString("    try:\n")
	b.WriteString("        os.unlink(tmp)\n")
	b.WriteString("    except OSError:\n")
	b.WriteString("        pass\n")
	b.WriteString("    raise\n")
	b.WriteString("PYEOF\n")
	b.WriteString("  elif command -v jq >/dev/null 2>&1; then\n")
	b.WriteString("    local tmp_json\n")
	b.WriteString("    tmp_json=\"$(mktemp \"${daemon_json%/*}/.daemon.json.XXXXXX\")\"\n")
	b.WriteString("    if [ -s \"$daemon_json\" ] && jq -e 'type == \"object\"' \"$daemon_json\" >/dev/null 2>&1; then\n")
	b.WriteString("      jq --arg root \"$docker_root\" '.[\"data-root\"] = $root' \"$daemon_json\" > \"$tmp_json\" || { rm -f \"$tmp_json\"; return 1; }\n")
	b.WriteString("    else\n")
	b.WriteString("      jq -n --arg root \"$docker_root\" '{\"data-root\": $root}' > \"$tmp_json\" || { rm -f \"$tmp_json\"; return 1; }\n")
	b.WriteString("    fi\n")
	b.WriteString("    chmod 0644 \"$tmp_json\"\n")
	b.WriteString("    mv \"$tmp_json\" \"$daemon_json\"\n")
	b.WriteString("  else\n")
	b.WriteString("    printf '{\"data-root\":\"%s\"}\\n' \"$docker_root\" > \"$daemon_json\"\n")
	b.WriteString("  fi\n")
	b.WriteString("}\n")
	b.WriteString("kiln_configure_docker_cache_root() {\n")
	b.WriteString("  local daemon_json=\"$1\"\n")
	b.WriteString("  local docker_root=\"$2\"\n")
	b.WriteString("  local daemon_dir=\"${daemon_json%/*}\"\n")
	b.WriteString("  if ! command -v dockerd >/dev/null 2>&1; then\n")
	b.WriteString("    return 0\n")
	b.WriteString("  fi\n")
	b.WriteString("  if ! mkdir -p \"$docker_root\" \"$daemon_dir\"; then\n")
	b.WriteString("    echo \"kiln: warning: failed to prepare $docker_root\" >&2\n")
	b.WriteString("    return 0\n")
	b.WriteString("  fi\n")
	b.WriteString("  local docker_active=0\n")
	b.WriteString("  if command -v systemctl >/dev/null 2>&1; then\n")
	b.WriteString("    if systemctl is-active --quiet docker.service 2>/dev/null || systemctl is-active --quiet docker.socket 2>/dev/null; then\n")
	b.WriteString("      docker_active=1\n")
	b.WriteString("    fi\n")
	b.WriteString("  fi\n")
	b.WriteString("  if [ \"$docker_active\" -ne 0 ] || ! kiln_docker_daemon_json_ready \"$daemon_json\" \"$docker_root\"; then\n")
	b.WriteString("    if [ \"$docker_active\" -ne 0 ]; then\n")
	b.WriteString("      systemctl stop docker.service docker.socket 2>/dev/null || true\n")
	b.WriteString("    fi\n")
	b.WriteString("    if ! kiln_merge_docker_daemon_json \"$daemon_json\" \"$docker_root\"; then\n")
	b.WriteString("      echo \"kiln: warning: failed to update $daemon_json\" >&2\n")
	b.WriteString("      return 0\n")
	b.WriteString("    fi\n")
	b.WriteString("  fi\n")
	b.WriteString("  if command -v systemctl >/dev/null 2>&1; then\n")
	b.WriteString("    if ! systemctl start docker.service; then\n")
	b.WriteString("      echo \"kiln: warning: docker start failed, wiping $docker_root and retrying once\" >&2\n")
	b.WriteString("      systemctl stop docker.service docker.socket 2>/dev/null || true\n")
	b.WriteString("      find \"$docker_root\" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} + 2>/dev/null || true\n")
	b.WriteString("      systemctl start docker.service || echo \"kiln: warning: docker retry start failed\" >&2\n")
	b.WriteString("    fi\n")
	b.WriteString("  fi\n")
	b.WriteString("}\n")
	b.WriteString("kiln_setup_cache_disk() {\n")
	b.WriteString("  local PATH=\"$PATH:/usr/sbin:/sbin\"\n")
	b.WriteString("  local dev=" + bashQuote(devPath) + "\n")
	b.WriteString("  local mnt=" + bashQuote(linuxCacheMountDir) + "\n")
	b.WriteString("  local kiln_dir=" + bashQuote(linuxCacheDir) + "\n")
	b.WriteString("  local docker_root=" + bashQuote(linuxDockerRootDir) + "\n")
	b.WriteString("  local daemon_json=" + bashQuote(linuxDockerDaemonJSON) + "\n")
	b.WriteString("  local fs_label=" + bashQuote(linuxCacheDiskLabel) + "\n")
	b.WriteString("  local i=0\n")
	b.WriteString("  while [ ! -b \"$dev\" ] && [ \"$i\" -lt " + waitSec + " ]; do\n")
	b.WriteString("    sleep 1\n")
	b.WriteString("    i=$((i + 1))\n")
	b.WriteString("  done\n")
	b.WriteString("  if [ ! -b \"$dev\" ]; then\n")
	b.WriteString("    echo \"kiln: warning: cache disk $dev not found after " + waitSec + "s, falling back to boot disk\" >&2\n")
	b.WriteString("    return 0\n")
	b.WriteString("  fi\n")
	b.WriteString("  if ! mountpoint -q \"$mnt\" 2>/dev/null; then\n")
	b.WriteString("    local fs_type=''\n")
	b.WriteString("    fs_type=\"$(blkid -o value -s TYPE \"$dev\" 2>/dev/null || true)\"\n")
	b.WriteString("    if [ -z \"$fs_type\" ]; then\n")
	b.WriteString("      if ! mkfs.ext4 -F -L \"$fs_label\" \"$dev\"; then\n")
	b.WriteString("        echo \"kiln: warning: mkfs.ext4 failed on $dev, falling back to boot disk\" >&2\n")
	b.WriteString("        return 0\n")
	b.WriteString("      fi\n")
	b.WriteString("    else\n")
	b.WriteString("      local fsck_rc=0\n")
	b.WriteString("      e2fsck -p \"$dev\" || fsck_rc=$?\n")
	b.WriteString("      if [ \"$fsck_rc\" -ge 4 ]; then\n")
	b.WriteString("        echo \"kiln: warning: e2fsck exited $fsck_rc on $dev, reformatting\" >&2\n")
	b.WriteString("        if ! mkfs.ext4 -F -L \"$fs_label\" \"$dev\"; then\n")
	b.WriteString("          echo \"kiln: warning: reformat mkfs.ext4 failed on $dev, falling back to boot disk\" >&2\n")
	b.WriteString("          return 0\n")
	b.WriteString("        fi\n")
	b.WriteString("      fi\n")
	b.WriteString("    fi\n")
	b.WriteString("    if ! mkdir -p \"$mnt\"; then\n")
	b.WriteString("      echo \"kiln: warning: mkdir $mnt failed, falling back to boot disk\" >&2\n")
	b.WriteString("      return 0\n")
	b.WriteString("    fi\n")
	b.WriteString("    if ! mount -o noatime \"$dev\" \"$mnt\"; then\n")
	b.WriteString("      echo \"kiln: warning: mount failed on $dev, reformatting and retrying once\" >&2\n")
	b.WriteString("      if ! mkfs.ext4 -F -L \"$fs_label\" \"$dev\" || ! mount -o noatime \"$dev\" \"$mnt\"; then\n")
	b.WriteString("        echo \"kiln: warning: cache disk mount retry failed on $dev, falling back to boot disk\" >&2\n")
	b.WriteString("        return 0\n")
	b.WriteString("      fi\n")
	b.WriteString("    fi\n")
	b.WriteString("  fi\n")
	b.WriteString("  if ! mkdir -p \"$kiln_dir\"; then\n")
	b.WriteString("    echo \"kiln: warning: failed to create $kiln_dir, falling back to boot disk\" >&2\n")
	b.WriteString("    umount \"$mnt\" 2>/dev/null || true\n")
	b.WriteString("    return 0\n")
	b.WriteString("  fi\n")
	b.WriteString("  export KILN_CACHE_DIR=\"$kiln_dir\"\n")
	b.WriteString("  kiln_configure_docker_cache_root \"$daemon_json\" \"$docker_root\"\n")
	b.WriteString("}\n")
	b.WriteString("kiln_setup_cache_disk\n")
}

func writeWindowsCacheDiskSetup(b *strings.Builder, disk *cloud.CacheDiskAttachment) {
	waitSec := strconv.Itoa(cacheDiskWaitSeconds)
	label := psQuote(windowsCacheDiskLabel)
	deviceName := psQuote(effectiveCacheDeviceName(disk))
	var expectedSizeGB int64
	if disk != nil {
		expectedSizeGB = disk.SizeGB
	}
	diskFilter := "-not $_.IsBoot -and -not $_.IsSystem -and $_.BusType -notin @('USB', 'File Backed Virtual')"
	if expectedSizeGB > 0 {
		diskFilter += " -and $_.Size -eq ([int64]" + strconv.FormatInt(expectedSizeGB, 10) + " * 1GB)"
	}

	b.WriteString("try {\n")
	b.WriteString("  $kilnDeviceName = " + deviceName + "\n")
	b.WriteString("  $metaCheckFailed = $false\n")
	b.WriteString("  $singleGCEDataDisk = $false\n")
	b.WriteString("  try {\n")
	b.WriteString("    $metaDisks = @(Invoke-RestMethod -Uri 'http://metadata.google.internal/computeMetadata/v1/instance/disks/?recursive=true' -Headers @{ 'Metadata-Flavor' = 'Google' } -TimeoutSec 5)\n")
	b.WriteString("    $nonBootMeta = @($metaDisks | Where-Object { $null -ne $_.index -and [int]$_.index -ne 0 -and -not $_.boot })\n")
	b.WriteString("    $matchedMeta = @($nonBootMeta | Where-Object { $_.deviceName -eq $kilnDeviceName })\n")
	b.WriteString("    if ($matchedMeta.Count -eq 0) {\n")
	b.WriteString("      Write-Warning \"kiln: GCE metadata does not list non-boot cache disk '$kilnDeviceName', falling back to boot disk\"\n")
	b.WriteString("      $metaCheckFailed = $true\n")
	b.WriteString("    } elseif ($nonBootMeta.Count -eq 1 -and $matchedMeta.Count -eq 1) {\n")
	b.WriteString("      $singleGCEDataDisk = $true\n")
	b.WriteString("    }\n")
	b.WriteString("  } catch {\n")
	b.WriteString("    Write-Warning ('kiln: GCE metadata disk query failed, proceeding with strict OS disk checks: ' + $_.Exception.Message)\n")
	b.WriteString("  }\n")
	b.WriteString("  $kilnCacheDisk = $null\n")
	b.WriteString("  $candidates = @()\n")
	b.WriteString("  if (-not $metaCheckFailed) {\n")
	b.WriteString("    for ($i = 0; $i -lt " + waitSec + "; $i++) {\n")
	b.WriteString("      $candidates = @(Get-Disk | Where-Object { " + diskFilter + " } | Sort-Object Number)\n")
	b.WriteString("      if ($candidates.Count -gt 0) { break }\n")
	b.WriteString("      Start-Sleep -Seconds 1\n")
	b.WriteString("    }\n")
	b.WriteString("    if ($candidates.Count -eq 0) {\n")
	b.WriteString("      Write-Warning 'kiln: cache disk not found after " + waitSec + "s, falling back to boot disk'\n")
	b.WriteString("    } elseif ($candidates.Count -eq 1) {\n")
	b.WriteString("      $kilnCacheDisk = $candidates[0]\n")
	b.WriteString("    } else {\n")
	b.WriteString("      $singleGCEDataDisk = $false\n")
	b.WriteString("      $labeledMatches = @()\n")
	b.WriteString("      foreach ($cand in $candidates) {\n")
	b.WriteString("        if ($cand.IsOffline) { continue }\n")
	b.WriteString("        $candParts = @(Get-Partition -DiskNumber $cand.Number -ErrorAction SilentlyContinue)\n")
	b.WriteString("        $hasLabel = $false\n")
	b.WriteString("        foreach ($cp in $candParts) {\n")
	b.WriteString("          $cv = Get-Volume -Partition $cp -ErrorAction SilentlyContinue\n")
	b.WriteString("          if ($null -ne $cv -and $cv.FileSystemLabel -eq " + label + ") {\n")
	b.WriteString("            $hasLabel = $true\n")
	b.WriteString("            break\n")
	b.WriteString("          }\n")
	b.WriteString("        }\n")
	b.WriteString("        if ($hasLabel) { $labeledMatches += $cand }\n")
	b.WriteString("      }\n")
	b.WriteString("      if ($labeledMatches.Count -eq 1) {\n")
	b.WriteString("        $kilnCacheDisk = $labeledMatches[0]\n")
	b.WriteString("      } else {\n")
	b.WriteString("        $summary = ($candidates | ForEach-Object { \"#$($_.Number)($([math]::Round($_.Size / 1GB, 1))GB)\" }) -join ', '\n")
	b.WriteString("        Write-Warning \"kiln: ambiguous cache disk candidates ($summary), falling back to boot disk\"\n")
	b.WriteString("      }\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("  if ($null -ne $kilnCacheDisk) {\n")
	b.WriteString("    if ($kilnCacheDisk.IsOffline) {\n")
	b.WriteString("      Set-Disk -Number $kilnCacheDisk.Number -IsOffline $false\n")
	b.WriteString("    }\n")
	b.WriteString("    if ($kilnCacheDisk.IsReadOnly) {\n")
	b.WriteString("      Set-Disk -Number $kilnCacheDisk.Number -IsReadOnly $false\n")
	b.WriteString("    }\n")
	b.WriteString("    $kilnCacheDisk = Get-Disk -Number $kilnCacheDisk.Number\n")
	b.WriteString("    $formatCacheDisk = {\n")
	b.WriteString("      param([int]$DiskNumber, [bool]$ClearFirst)\n")
	b.WriteString("      if ($ClearFirst) {\n")
	b.WriteString("        Clear-Disk -Number $DiskNumber -RemoveData -RemoveOEM -Confirm:$false\n")
	b.WriteString("      }\n")
	b.WriteString("      Initialize-Disk -Number $DiskNumber -PartitionStyle GPT\n")
	b.WriteString("      $kInUse = Get-Partition -DriveLetter K -ErrorAction SilentlyContinue\n")
	b.WriteString("      if ($null -eq $kInUse) {\n")
	b.WriteString("        $part = New-Partition -DiskNumber $DiskNumber -UseMaximumSize -DriveLetter K\n")
	b.WriteString("      } else {\n")
	b.WriteString("        $part = New-Partition -DiskNumber $DiskNumber -UseMaximumSize -AssignDriveLetter\n")
	b.WriteString("      }\n")
	b.WriteString("      Format-Volume -Partition $part -FileSystem NTFS -NewFileSystemLabel " + label + " -Confirm:$false | Out-Null\n")
	b.WriteString("      return [string]$part.DriveLetter\n")
	b.WriteString("    }\n")
	b.WriteString("    $driveLetter = ''\n")
	b.WriteString("    if ($kilnCacheDisk.PartitionStyle -eq 'RAW') {\n")
	b.WriteString("      $driveLetter = & $formatCacheDisk $kilnCacheDisk.Number $false\n")
	b.WriteString("    } else {\n")
	b.WriteString("      $allParts = @(Get-Partition -DiskNumber $kilnCacheDisk.Number -ErrorAction SilentlyContinue)\n")
	b.WriteString("      $targetPart = $null\n")
	b.WriteString("      $foreignLabels = @()\n")
	b.WriteString("      foreach ($p in $allParts) {\n")
	b.WriteString("        $vol = Get-Volume -Partition $p -ErrorAction SilentlyContinue\n")
	b.WriteString("        if ($null -ne $vol -and -not [string]::IsNullOrWhiteSpace($vol.FileSystemLabel)) {\n")
	b.WriteString("          if ($vol.FileSystemLabel -eq " + label + ") {\n")
	b.WriteString("            if ($p.Type -eq 'Basic' -and $null -eq $targetPart) {\n")
	b.WriteString("              $targetPart = $p\n")
	b.WriteString("            }\n")
	b.WriteString("          } else {\n")
	b.WriteString("            $foreignLabels += $vol.FileSystemLabel\n")
	b.WriteString("          }\n")
	b.WriteString("        }\n")
	b.WriteString("      }\n")
	b.WriteString("      if ($null -eq $targetPart) {\n")
	b.WriteString("        if ($singleGCEDataDisk -and $foreignLabels.Count -eq 0) {\n")
	b.WriteString("          Write-Warning \"kiln: single GCE cache disk #$($kilnCacheDisk.Number) missing KILN-CACHE volume with no foreign labels, rebuilding disk\"\n")
	b.WriteString("          $driveLetter = & $formatCacheDisk $kilnCacheDisk.Number $true\n")
	b.WriteString("        } else {\n")
	b.WriteString("          Write-Warning (\"kiln: refusing to clear non-RAW disk #$($kilnCacheDisk.Number) without KILN-CACHE label (singleGCE=$singleGCEDataDisk, foreignLabels='\" + ($foreignLabels -join ',') + \"'), falling back to boot disk\")\n")
	b.WriteString("        }\n")
	b.WriteString("      } else {\n")
	b.WriteString("        if ($targetPart.DriveLetter -and $targetPart.DriveLetter -ne [char]0) {\n")
	b.WriteString("          $driveLetter = [string]$targetPart.DriveLetter\n")
	b.WriteString("        }\n")
	b.WriteString("        if ($driveLetter -ne 'K') {\n")
	b.WriteString("          $kInUse = Get-Partition -DriveLetter K -ErrorAction SilentlyContinue\n")
	b.WriteString("          if ($null -eq $kInUse) {\n")
	b.WriteString("            Set-Partition -InputObject $targetPart -NewDriveLetter K\n")
	b.WriteString("            $driveLetter = 'K'\n")
	b.WriteString("          } elseif (-not $driveLetter) {\n")
	b.WriteString("            Add-PartitionAccessPath -InputObject $targetPart -AssignDriveLetter\n")
	b.WriteString("            $targetPart = Get-Partition -DiskNumber $kilnCacheDisk.Number -PartitionNumber $targetPart.PartitionNumber\n")
	b.WriteString("            if ($targetPart.DriveLetter -and $targetPart.DriveLetter -ne [char]0) {\n")
	b.WriteString("              $driveLetter = [string]$targetPart.DriveLetter\n")
	b.WriteString("            }\n")
	b.WriteString("          }\n")
	b.WriteString("        }\n")
	b.WriteString("        $writable = $false\n")
	b.WriteString("        if ($driveLetter) {\n")
	b.WriteString("          try {\n")
	b.WriteString("            $probe = \"$($driveLetter):\\.kiln-cache-probe\"\n")
	b.WriteString("            Set-Content -Path $probe -Value 'ok' -Encoding ASCII -Force\n")
	b.WriteString("            Remove-Item -Path $probe -Force\n")
	b.WriteString("            $writable = $true\n")
	b.WriteString("          } catch {\n")
	b.WriteString("            Write-Warning (\"kiln: cache volume $($driveLetter): probe failed: \" + $_.Exception.Message)\n")
	b.WriteString("          }\n")
	b.WriteString("        }\n")
	b.WriteString("        if (-not $writable) {\n")
	b.WriteString("          if ($foreignLabels.Count -eq 0) {\n")
	b.WriteString("            Write-Warning \"kiln: rebuilding unwritable KILN-CACHE disk #$($kilnCacheDisk.Number)\"\n")
	b.WriteString("            $driveLetter = & $formatCacheDisk $kilnCacheDisk.Number $true\n")
	b.WriteString("          } else {\n")
	b.WriteString("            Write-Warning (\"kiln: refusing to clear unwritable disk #$($kilnCacheDisk.Number) with foreign labels '\" + ($foreignLabels -join ',') + \"', falling back to boot disk\")\n")
	b.WriteString("            $driveLetter = ''\n")
	b.WriteString("          }\n")
	b.WriteString("        }\n")
	b.WriteString("      }\n")
	b.WriteString("    }\n")
	b.WriteString("    if ($driveLetter) {\n")
	b.WriteString("      $driveRoot = \"$($driveLetter):\\\"\n")
	b.WriteString("      try { Add-MpPreference -ExclusionPath $driveRoot -ErrorAction SilentlyContinue } catch {}\n")
	b.WriteString("      $cacheDir = \"$($driveLetter):\\kiln\"\n")
	b.WriteString("      New-Item -ItemType Directory -Force -Path $cacheDir | Out-Null\n")
	b.WriteString("      $env:KILN_CACHE_DIR = $cacheDir\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("} catch {\n")
	b.WriteString("  Write-Warning ('kiln: cache disk setup failed, falling back to boot disk: ' + $_.Exception.Message)\n")
	b.WriteString("}\n")
}
