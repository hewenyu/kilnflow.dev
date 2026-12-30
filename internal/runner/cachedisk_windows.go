//go:build windows

package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

const (
	ioctlDiskGetDriveLayoutEx        uint32 = 0x00070050
	ioctlDiskGetLengthInfo           uint32 = 0x0007405C
	ioctlDiskGetDiskAttributes       uint32 = 0x000700F0
	ioctlStorageQueryProperty        uint32 = 0x002D1400
	ioctlVolumeGetVolumeDiskExtents  uint32 = 0x00560000
	maxWindowsPhysicalDrives                = 128
	windowsOnlineVolumeSettleTimeout        = 5 * time.Second
	windowsOnlineVolumeSettlePoll           = 200 * time.Millisecond
)

func preparePlatformCacheDisk(ctx context.Context, opts CacheDiskOptions) string {
	return prepareWindowsCacheDisk(ctx, opts, realWindowsDiskOps{})
}

type realWindowsDiskOps struct{}

type winVolumeInfo struct {
	Label       string
	DriveLetter string
	DiskNumber  int
	StartOffset int64
}

func (realWindowsDiskOps) ListDisks(_ context.Context) ([]windowsDiskInfo, error) {
	bootDisks, err := detectWindowsBootDisks()
	if err != nil {
		return nil, err
	}
	volumes := enumerateWindowsVolumes()
	var disks []windowsDiskInfo
	for num := range maxWindowsPhysicalDrives {
		d, exists, err := inspectWindowsPhysicalDrive(num, bootDisks, volumes)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		disks = append(disks, d)
	}
	return disks, nil
}

func (realWindowsDiskOps) GetDisk(_ context.Context, diskNumber int) (windowsDiskInfo, error) {
	bootDisks, err := detectWindowsBootDisks()
	if err != nil {
		return windowsDiskInfo{}, err
	}
	volumes := enumerateWindowsVolumes()
	d, exists, err := inspectWindowsPhysicalDrive(diskNumber, bootDisks, volumes)
	if err != nil {
		return windowsDiskInfo{}, err
	}
	if !exists {
		return windowsDiskInfo{}, fmt.Errorf("physical drive %d not found", diskNumber)
	}
	return d, nil
}

func (realWindowsDiskOps) IsDriveLetterInUse(letter string) bool {
	l := normalizeWindowsDriveLetter(letter)
	if l == "" {
		return true
	}
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return true
	}
	bit := uint32(1) << (l[0] - 'A')
	return mask&bit != 0
}

func (o realWindowsDiskOps) SetDiskOnline(ctx context.Context, diskNumber int) error {
	script := fmt.Sprintf("$ErrorActionPreference = 'Stop'; Set-Disk -Number %d -IsOffline $false", diskNumber)
	if _, err := runWindowsPowerShell(ctx, script); err != nil {
		return err
	}
	// Windows 联机后由 Volume Manager 异步挂载既有卷，短暂等待卷标就绪避免误判为无卷标盘。
	o.waitOnlineVolumesSettled(ctx, diskNumber)
	return ctx.Err()
}

func (o realWindowsDiskOps) waitOnlineVolumesSettled(ctx context.Context, diskNumber int) {
	deadline := time.Now().Add(windowsOnlineVolumeSettleTimeout)
	for {
		d, err := o.GetDisk(ctx, diskNumber)
		if err == nil {
			if strings.EqualFold(d.PartitionStyle, "RAW") {
				return
			}
			allBasicReady := true
			for _, p := range d.Partitions {
				if !strings.EqualFold(p.Type, "Basic") {
					continue
				}
				if p.VolumeLabel == "" && p.DriveLetter == "" {
					allBasicReady = false
					break
				}
			}
			if allBasicReady {
				return
			}
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return
		}
		runnerkit.SleepCtx(ctx, min(windowsOnlineVolumeSettlePoll, rem))
		if ctx.Err() != nil {
			return
		}
	}
}

func (realWindowsDiskOps) SetDiskReadWrite(ctx context.Context, diskNumber int) error {
	script := fmt.Sprintf("$ErrorActionPreference = 'Stop'; Set-Disk -Number %d -IsReadOnly $false", diskNumber)
	_, err := runWindowsPowerShell(ctx, script)
	return err
}

func (realWindowsDiskOps) FormatCacheDisk(ctx context.Context, diskNumber int, clearFirst bool, label, desiredLetter string) (string, error) {
	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Stop'\n")
	b.WriteString("$ProgressPreference = 'SilentlyContinue'\n")
	b.WriteString("$WarningPreference = 'SilentlyContinue'\n")
	if clearFirst {
		fmt.Fprintf(&b, "Clear-Disk -Number %d -RemoveData -RemoveOEM -Confirm:$false\n", diskNumber)
	}
	fmt.Fprintf(&b, "Initialize-Disk -Number %d -PartitionStyle GPT\n", diskNumber)
	letter := normalizeWindowsDriveLetter(desiredLetter)
	if letter != "" {
		fmt.Fprintf(&b, "$part = New-Partition -DiskNumber %d -UseMaximumSize -DriveLetter %s\n", diskNumber, letter)
	} else {
		fmt.Fprintf(&b, "$part = New-Partition -DiskNumber %d -UseMaximumSize -AssignDriveLetter\n", diskNumber)
	}
	fmt.Fprintf(&b, "Format-Volume -Partition $part -FileSystem NTFS -NewFileSystemLabel '%s' -Confirm:$false | Out-Null\n", strings.ReplaceAll(label, "'", "''"))
	fmt.Fprintf(&b, "[Console]::Out.WriteLine('%s' + [string]$part.DriveLetter)", windowsDriveLetterMarker)
	out, err := runWindowsPowerShell(ctx, b.String())
	if err != nil {
		return "", err
	}
	return parseWindowsDriveLetterOutput(out)
}

func (realWindowsDiskOps) SetPartitionDriveLetter(ctx context.Context, diskNumber, partitionNumber int, letter string) error {
	l := normalizeWindowsDriveLetter(letter)
	if l == "" {
		return fmt.Errorf("invalid drive letter %q", letter)
	}
	script := fmt.Sprintf("$ErrorActionPreference = 'Stop'; Set-Partition -DiskNumber %d -PartitionNumber %d -NewDriveLetter %s", diskNumber, partitionNumber, l)
	_, err := runWindowsPowerShell(ctx, script)
	return err
}

func (realWindowsDiskOps) AssignPartitionDriveLetter(ctx context.Context, diskNumber, partitionNumber int) (string, error) {
	script := fmt.Sprintf(
		"$ErrorActionPreference = 'Stop'\n$ProgressPreference = 'SilentlyContinue'\n$WarningPreference = 'SilentlyContinue'\nAdd-PartitionAccessPath -DiskNumber %d -PartitionNumber %d -AssignDriveLetter\n$p = Get-Partition -DiskNumber %d -PartitionNumber %d\n[Console]::Out.WriteLine('%s' + [string]$p.DriveLetter)",
		diskNumber, partitionNumber, diskNumber, partitionNumber, windowsDriveLetterMarker,
	)
	out, err := runWindowsPowerShell(ctx, script)
	if err != nil {
		return "", err
	}
	return parseWindowsDriveLetterOutput(out)
}

func (realWindowsDiskOps) ProbeWritable(driveRoot string) error {
	probe := filepath.Join(driveRoot, windowsCacheProbeFile)
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return err
	}
	return os.Remove(probe)
}

func (realWindowsDiskOps) AddDefenderExclusion(ctx context.Context, driveRoot string) error {
	script := fmt.Sprintf("try { Add-MpPreference -ExclusionPath '%s' -ErrorAction SilentlyContinue } catch {}", strings.ReplaceAll(driveRoot, "'", "''"))
	_, err := runWindowsPowerShell(ctx, script)
	return err
}

func (realWindowsDiskOps) MkdirAll(path string) error {
	return os.MkdirAll(path, 0o755)
}

func runWindowsPowerShell(ctx context.Context, script string) (string, error) {
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}

func openWindowsDevice(path string, access uint32) (windows.Handle, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(
		ptr,
		access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		0,
		0,
	)
}

func detectWindowsBootDisks() (map[int]bool, error) {
	sysDrive := strings.TrimRight(cmp.Or(os.Getenv("SystemDrive"), "C:"), `\`)
	h, err := openWindowsDevice(`\\.\`+sysDrive, 0)
	if err != nil {
		return nil, fmt.Errorf("open system drive %s: %w", sysDrive, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	extents, err := queryWindowsVolumeExtents(h)
	if err != nil {
		return nil, fmt.Errorf("query boot disk extents for %s: %w", sysDrive, err)
	}
	if len(extents) == 0 {
		return nil, fmt.Errorf("system drive %s returned zero disk extents", sysDrive)
	}
	out := make(map[int]bool, len(extents))
	for _, ext := range extents {
		out[ext.DiskNumber] = true
	}
	return out, nil
}

func enumerateWindowsVolumes() []winVolumeInfo {
	var out []winVolumeInfo
	const bufLen uint32 = 512
	var buf [bufLen]uint16
	findHandle, err := windows.FindFirstVolume(&buf[0], bufLen)
	if err != nil {
		return out
	}
	defer func() { _ = windows.FindVolumeClose(findHandle) }()

	for {
		volPath := windows.UTF16ToString(buf[:])
		out = append(out, inspectWindowsVolume(volPath)...)
		if err := windows.FindNextVolume(findHandle, &buf[0], bufLen); err != nil {
			break
		}
	}
	return out
}

func inspectWindowsVolume(volPath string) []winVolumeInfo {
	devPath := strings.TrimRight(volPath, `\`)
	h, err := openWindowsDevice(devPath, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(h) }()
	extents, err := queryWindowsVolumeExtents(h)
	if err != nil || len(extents) == 0 {
		return nil
	}

	label := queryWindowsVolumeLabel(volPath)
	driveLetter := queryWindowsVolumeDriveLetter(volPath)
	out := make([]winVolumeInfo, 0, len(extents))
	for _, ext := range extents {
		out = append(out, winVolumeInfo{
			Label:       label,
			DriveLetter: driveLetter,
			DiskNumber:  ext.DiskNumber,
			StartOffset: ext.StartingOffset,
		})
	}
	return out
}

func queryWindowsVolumeLabel(volPath string) string {
	rootPtr, err := windows.UTF16PtrFromString(volPath)
	if err != nil {
		return ""
	}
	const labelBufLen uint32 = 256
	var labelBuf [labelBufLen]uint16
	if err := windows.GetVolumeInformation(rootPtr, &labelBuf[0], labelBufLen, nil, nil, nil, nil, 0); err != nil {
		return ""
	}
	return strings.TrimSpace(windows.UTF16ToString(labelBuf[:]))
}

func queryWindowsVolumeDriveLetter(volPath string) string {
	volPtr, err := windows.UTF16PtrFromString(volPath)
	if err != nil {
		return ""
	}
	bufLen := uint32(512)
	buf := make([]uint16, bufLen)
	var retLen uint32
	err = windows.GetVolumePathNamesForVolumeName(volPtr, &buf[0], bufLen, &retLen)
	if errors.Is(err, windows.ERROR_MORE_DATA) && retLen > 0 {
		bufLen = retLen
		buf = make([]uint16, bufLen)
		err = windows.GetVolumePathNamesForVolumeName(volPtr, &buf[0], bufLen, &retLen)
	}
	if err != nil {
		return ""
	}
	return extractWindowsDriveLetterFromPaths(splitUTF16MultiString(buf))
}

func splitUTF16MultiString(buf []uint16) []string {
	var out []string
	start := 0
	for i, v := range buf {
		if v != 0 {
			continue
		}
		if i == start {
			break
		}
		out = append(out, string(utf16.Decode(buf[start:i])))
		start = i + 1
	}
	return out
}

func queryWindowsVolumeExtents(h windows.Handle) ([]volumeExtent, error) {
	bufLen := uint32(512)
	for {
		buf := make([]byte, bufLen)
		var returned uint32
		err := windows.DeviceIoControl(h, ioctlVolumeGetVolumeDiskExtents, nil, 0, &buf[0], bufLen, &returned, nil)
		if errors.Is(err, windows.ERROR_MORE_DATA) && bufLen < 65536 {
			bufLen *= 2
			continue
		}
		if err != nil {
			return nil, err
		}
		return parseWindowsVolumeDiskExtents(buf[:returned])
	}
}

func inspectWindowsPhysicalDrive(num int, bootDisks map[int]bool, volumes []winVolumeInfo) (windowsDiskInfo, bool, error) {
	path := fmt.Sprintf(`\\.\PhysicalDrive%d`, num)
	h, err := openWindowsDevice(path, windows.GENERIC_READ)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return windowsDiskInfo{}, false, nil
		}
		return windowsDiskInfo{}, true, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	sizeBytes, err := queryWindowsDiskLength(h)
	if err != nil {
		return windowsDiskInfo{}, true, fmt.Errorf("query disk length %s: %w", path, err)
	}
	busType, err := queryWindowsBusType(h)
	if err != nil {
		return windowsDiskInfo{}, true, fmt.Errorf("query bus type %s: %w", path, err)
	}
	offline, readOnly, err := queryWindowsDiskAttributes(h)
	if err != nil {
		return windowsDiskInfo{}, true, fmt.Errorf("query disk attributes %s: %w", path, err)
	}
	style, isSystem, parts, err := queryWindowsDriveLayout(h)
	if err != nil {
		if !offline {
			return windowsDiskInfo{}, true, fmt.Errorf("query drive layout %s: %w", path, err)
		}
		style = "UNKNOWN"
	}

	matchedVol := make([]bool, len(volumes))
	for i := range parts {
		for vi, v := range volumes {
			if v.DiskNumber == num && v.StartOffset == parts[i].StartingOffset {
				parts[i].VolumeLabel = v.Label
				parts[i].DriveLetter = v.DriveLetter
				matchedVol[vi] = true
				break
			}
		}
	}
	for vi, v := range volumes {
		if matchedVol[vi] || v.DiskNumber != num || v.Label == "" {
			continue
		}
		parts = append(parts, windowsPartitionInfo{
			StartingOffset: v.StartOffset,
			Type:           "Other",
			DriveLetter:    v.DriveLetter,
			VolumeLabel:    v.Label,
		})
	}

	return windowsDiskInfo{
		Number:         num,
		SizeBytes:      sizeBytes,
		IsBoot:         bootDisks[num],
		IsSystem:       isSystem || bootDisks[num],
		IsOffline:      offline,
		IsReadOnly:     readOnly,
		BusType:        busType,
		PartitionStyle: cmp.Or(style, "UNKNOWN"),
		Partitions:     parts,
	}, true, nil
}

func queryWindowsDiskLength(h windows.Handle) (int64, error) {
	var buf [8]byte
	var returned uint32
	if err := windows.DeviceIoControl(h, ioctlDiskGetLengthInfo, nil, 0, &buf[0], uint32(len(buf)), &returned, nil); err != nil {
		return 0, err
	}
	if returned < 8 {
		return 0, errors.New("short GET_LENGTH_INFORMATION response")
	}
	//nolint:gosec // G115：Windows LARGE_INTEGER 磁盘字节长度为非负 64 位整数
	return int64(binary.LittleEndian.Uint64(buf[:8])), nil
}

func queryWindowsDiskAttributes(h windows.Handle) (offline, readOnly bool, err error) {
	var buf [16]byte
	var returned uint32
	if err := windows.DeviceIoControl(h, ioctlDiskGetDiskAttributes, nil, 0, &buf[0], uint32(len(buf)), &returned, nil); err != nil {
		if errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
			return false, false, nil
		}
		return false, false, err
	}
	return parseWindowsDiskAttributes(buf[:returned])
}

func queryWindowsBusType(h windows.Handle) (string, error) {
	const outLen uint32 = 1024
	var query [12]byte
	var out [outLen]byte
	var returned uint32
	if err := windows.DeviceIoControl(h, ioctlStorageQueryProperty, &query[0], uint32(len(query)), &out[0], outLen, &returned, nil); err != nil {
		return "", err
	}
	return parseWindowsStorageBusType(out[:returned])
}

func queryWindowsDriveLayout(h windows.Handle) (style string, isSystem bool, parts []windowsPartitionInfo, err error) {
	bufLen := uint32(32768)
	for {
		buf := make([]byte, bufLen)
		var returned uint32
		err := windows.DeviceIoControl(h, ioctlDiskGetDriveLayoutEx, nil, 0, &buf[0], bufLen, &returned, nil)
		if errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) && bufLen < 262144 {
			bufLen *= 2
			continue
		}
		if err != nil {
			return "", false, nil, err
		}
		return parseWindowsDriveLayoutEx(buf[:returned])
	}
}
