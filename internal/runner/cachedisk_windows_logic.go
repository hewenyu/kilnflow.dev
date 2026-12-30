package runner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

const (
	windowsBusTypeUSB               uint32 = 7
	windowsBusTypeFileBackedVirtual uint32 = 15

	windowsDiskAttrOffline  uint64 = 0x1
	windowsDiskAttrReadOnly uint64 = 0x2

	partitionStyleMBR uint32 = 0
	partitionStyleGPT uint32 = 1
	partitionStyleRAW uint32 = 2

	driveLayoutHeaderSize    = 48
	partitionEntrySize       = 144
	diskExtentSize           = 24
	volumeExtentsHeader      = 8
	giBBytes                 = int64(1) << 30
	windowsDriveLetterMarker = "KILN_DRIVE_LETTER="
)

var (
	gptTypeBasicData = []byte{0xa2, 0xa0, 0xd0, 0xeb, 0xe5, 0xb9, 0x33, 0x44, 0x87, 0xc0, 0x68, 0xb6, 0xb7, 0x26, 0x99, 0xc7}
	gptTypeEFISystem = []byte{0x28, 0x73, 0x2a, 0xc1, 0x1f, 0xf8, 0xd2, 0x11, 0xba, 0x4b, 0x00, 0xa0, 0xc9, 0x3e, 0xc9, 0x3b}
	gptTypeMSR       = []byte{0x16, 0xe3, 0xc9, 0xe3, 0x5c, 0x0b, 0xb8, 0x4d, 0x81, 0x7d, 0xf9, 0x2d, 0xf0, 0x02, 0x15, 0xae}
)

type windowsPartitionInfo struct {
	PartitionNumber int
	StartingOffset  int64
	Type            string
	DriveLetter     string
	VolumeLabel     string
}

type windowsDiskInfo struct {
	Number         int
	SizeBytes      int64
	IsBoot         bool
	IsSystem       bool
	IsOffline      bool
	IsReadOnly     bool
	BusType        string
	PartitionStyle string
	Partitions     []windowsPartitionInfo
}

type windowsDiskOps interface {
	ListDisks(ctx context.Context) ([]windowsDiskInfo, error)
	GetDisk(ctx context.Context, diskNumber int) (windowsDiskInfo, error)
	IsDriveLetterInUse(letter string) bool
	SetDiskOnline(ctx context.Context, diskNumber int) error
	SetDiskReadWrite(ctx context.Context, diskNumber int) error
	FormatCacheDisk(ctx context.Context, diskNumber int, clearFirst bool, label, desiredLetter string) (string, error)
	SetPartitionDriveLetter(ctx context.Context, diskNumber, partitionNumber int, letter string) error
	AssignPartitionDriveLetter(ctx context.Context, diskNumber, partitionNumber int) (string, error)
	ProbeWritable(driveRoot string) error
	AddDefenderExclusion(ctx context.Context, driveRoot string) error
	MkdirAll(path string) error
}

type volumeExtent struct {
	DiskNumber     int
	StartingOffset int64
}

func prepareWindowsCacheDisk(ctx context.Context, opts CacheDiskOptions, ops windowsDiskOps) string {
	opts = opts.normalized()
	singleGCEDataDisk := false
	metaRes, metaErr := queryGCEMetadataDisks(ctx, opts.MetadataURL, opts.DeviceName, opts.HTTPClient)
	switch {
	case metaErr != nil:
		fmt.Fprintf(opts.Stderr, "kiln: warning: GCE metadata disk query failed, proceeding with strict OS disk checks: %v\n", metaErr)
	case metaRes.MatchedCount == 0:
		fmt.Fprintf(opts.Stderr, "kiln: warning: GCE metadata does not list non-boot cache disk %q, falling back to boot disk\n", opts.DeviceName)
		return ""
	default:
		singleGCEDataDisk = metaRes.SingleGCEDataDisk
	}

	candidates, ok := pollWindowsCandidateDisks(ctx, opts, ops)
	if !ok {
		return ""
	}

	selected, singleGCEDataDisk, ok := selectWindowsCacheDisk(opts, candidates, singleGCEDataDisk)
	if !ok {
		return ""
	}

	disk, ok := ensureWindowsDiskOnlineWritable(ctx, opts, ops, selected)
	if !ok {
		return ""
	}

	driveLetter := prepareWindowsDiskVolume(ctx, opts, ops, disk, singleGCEDataDisk)
	driveLetter = normalizeWindowsDriveLetter(driveLetter)
	if driveLetter == "" {
		return ""
	}

	driveRoot := driveLetter + `:\`
	if err := ops.AddDefenderExclusion(ctx, driveRoot); err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: Add-MpPreference exclusion for %s failed: %v\n", driveRoot, err)
	}
	cacheDir := driveLetter + `:\kiln`
	if err := ops.MkdirAll(cacheDir); err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: failed to create %s, falling back to boot disk: %v\n", cacheDir, err)
		return ""
	}
	return cacheDir
}

func pollWindowsCandidateDisks(ctx context.Context, opts CacheDiskOptions, ops windowsDiskOps) ([]windowsDiskInfo, bool) {
	deadline := time.Now().Add(opts.WaitTimeout)
	for {
		disks, err := ops.ListDisks(ctx)
		if err != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: failed to list Windows disks: %v\n", err)
		} else if cands := filterWindowsCandidateDisks(disks, opts.SizeGB); len(cands) > 0 {
			return cands, true
		}
		if ctx.Err() != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk wait cancelled, falling back to boot disk\n")
			return nil, false
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk not found after %ds, falling back to boot disk\n", int(opts.WaitTimeout/time.Second))
			return nil, false
		}
		runnerkit.SleepCtx(ctx, min(opts.PollInterval, rem))
		if ctx.Err() != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache disk wait cancelled, falling back to boot disk\n")
			return nil, false
		}
	}
}

func filterWindowsCandidateDisks(disks []windowsDiskInfo, expectedSizeGB int64) []windowsDiskInfo {
	var cands []windowsDiskInfo
	for _, d := range disks {
		if d.IsBoot || d.IsSystem {
			continue
		}
		if isExcludedWindowsBusType(d.BusType) {
			continue
		}
		if expectedSizeGB > 0 && d.SizeBytes != expectedSizeGB*giBBytes {
			continue
		}
		cands = append(cands, d)
	}
	slices.SortFunc(cands, func(a, b windowsDiskInfo) int {
		return a.Number - b.Number
	})
	return cands
}

func isExcludedWindowsBusType(busType string) bool {
	b := strings.ToLower(strings.TrimSpace(busType))
	return b == "usb" || b == "file backed virtual"
}

func selectWindowsCacheDisk(opts CacheDiskOptions, candidates []windowsDiskInfo, singleGCEDataDisk bool) (windowsDiskInfo, bool, bool) {
	if len(candidates) == 1 {
		return candidates[0], singleGCEDataDisk, true
	}
	var labeled []windowsDiskInfo
	for _, cand := range candidates {
		if cand.IsOffline {
			continue
		}
		if diskHasLabel(cand, windowsCacheDiskLabel) {
			labeled = append(labeled, cand)
		}
	}
	if len(labeled) == 1 {
		return labeled[0], false, true
	}
	parts := make([]string, 0, len(candidates))
	for _, c := range candidates {
		gb := float64(c.SizeBytes) / float64(giBBytes)
		parts = append(parts, fmt.Sprintf("#%d(%.1fGB)", c.Number, gb))
	}
	fmt.Fprintf(opts.Stderr, "kiln: warning: ambiguous cache disk candidates (%s), falling back to boot disk\n", strings.Join(parts, ", "))
	return windowsDiskInfo{}, false, false
}

func diskHasLabel(d windowsDiskInfo, label string) bool {
	for _, p := range d.Partitions {
		if p.VolumeLabel == label {
			return true
		}
	}
	return false
}

func ensureWindowsDiskOnlineWritable(ctx context.Context, opts CacheDiskOptions, ops windowsDiskOps, disk windowsDiskInfo) (windowsDiskInfo, bool) {
	if disk.IsOffline {
		if err := ops.SetDiskOnline(ctx, disk.Number); err != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: failed to bring disk #%d online, falling back to boot disk: %v\n", disk.Number, err)
			return windowsDiskInfo{}, false
		}
	}
	if disk.IsReadOnly {
		if err := ops.SetDiskReadWrite(ctx, disk.Number); err != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: failed to clear read-only on disk #%d, falling back to boot disk: %v\n", disk.Number, err)
			return windowsDiskInfo{}, false
		}
	}
	refreshed, err := ops.GetDisk(ctx, disk.Number)
	if err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: failed to inspect disk #%d, falling back to boot disk: %v\n", disk.Number, err)
		return windowsDiskInfo{}, false
	}
	return refreshed, true
}

func prepareWindowsDiskVolume(ctx context.Context, opts CacheDiskOptions, ops windowsDiskOps, disk windowsDiskInfo, singleGCEDataDisk bool) string {
	format := func(clearFirst bool) string {
		desired := ""
		if !ops.IsDriveLetterInUse("K") {
			desired = "K"
		}
		letter, err := ops.FormatCacheDisk(ctx, disk.Number, clearFirst, windowsCacheDiskLabel, desired)
		if err != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: failed to format cache disk #%d, falling back to boot disk: %v\n", disk.Number, err)
			return ""
		}
		normalized := normalizeWindowsDriveLetter(letter)
		if normalized == "" {
			fmt.Fprintf(opts.Stderr, "kiln: warning: formatted cache disk #%d returned invalid drive letter %q, falling back to boot disk\n", disk.Number, letter)
			return ""
		}
		return normalized
	}

	style := strings.ToUpper(strings.TrimSpace(disk.PartitionStyle))
	if style == "" || style == "UNKNOWN" {
		fmt.Fprintf(opts.Stderr, "kiln: warning: disk #%d has unknown partition style %q, refusing to modify, falling back to boot disk\n", disk.Number, disk.PartitionStyle)
		return ""
	}
	if style == "RAW" {
		if len(disk.Partitions) > 0 {
			fmt.Fprintf(opts.Stderr, "kiln: warning: disk #%d reports RAW style with %d existing partitions/volumes, refusing to format, falling back to boot disk\n", disk.Number, len(disk.Partitions))
			return ""
		}
		return format(false)
	}

	var targetPart *windowsPartitionInfo
	var foreignLabels []string
	for i := range disk.Partitions {
		p := &disk.Partitions[i]
		lbl := strings.TrimSpace(p.VolumeLabel)
		if lbl == "" {
			continue
		}
		if lbl == windowsCacheDiskLabel {
			if strings.EqualFold(p.Type, "Basic") && targetPart == nil {
				targetPart = p
			}
			continue
		}
		foreignLabels = append(foreignLabels, lbl)
	}

	if targetPart == nil {
		if singleGCEDataDisk && len(foreignLabels) == 0 {
			fmt.Fprintf(opts.Stderr, "kiln: warning: single GCE cache disk #%d missing %s volume with no foreign labels, rebuilding disk\n", disk.Number, windowsCacheDiskLabel)
			return format(true)
		}
		fmt.Fprintf(opts.Stderr, "kiln: warning: refusing to clear non-RAW disk #%d without %s label (singleGCE=%t, foreignLabels=%q), falling back to boot disk\n",
			disk.Number, windowsCacheDiskLabel, singleGCEDataDisk, strings.Join(foreignLabels, ","))
		return ""
	}

	driveLetter, ok := bindWindowsPartitionDriveLetter(ctx, opts, ops, disk.Number, *targetPart)
	if !ok {
		return ""
	}

	writable := false
	if driveLetter != "" {
		if err := ops.ProbeWritable(driveLetter + `:\`); err != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: cache volume %s: probe failed: %v\n", driveLetter, err)
		} else {
			writable = true
		}
	}
	if writable {
		return driveLetter
	}

	if len(foreignLabels) == 0 {
		fmt.Fprintf(opts.Stderr, "kiln: warning: rebuilding unwritable %s disk #%d\n", windowsCacheDiskLabel, disk.Number)
		return format(true)
	}
	fmt.Fprintf(opts.Stderr, "kiln: warning: refusing to clear unwritable disk #%d with foreign labels %q, falling back to boot disk\n",
		disk.Number, strings.Join(foreignLabels, ","))
	return ""
}

func bindWindowsPartitionDriveLetter(ctx context.Context, opts CacheDiskOptions, ops windowsDiskOps, diskNumber int, part windowsPartitionInfo) (string, bool) {
	driveLetter := normalizeWindowsDriveLetter(part.DriveLetter)
	if driveLetter == "K" {
		return "K", true
	}
	if !ops.IsDriveLetterInUse("K") {
		if err := ops.SetPartitionDriveLetter(ctx, diskNumber, part.PartitionNumber, "K"); err != nil {
			fmt.Fprintf(opts.Stderr, "kiln: warning: failed to bind disk #%d partition %d to K:, falling back to boot disk: %v\n", diskNumber, part.PartitionNumber, err)
			return "", false
		}
		return "K", true
	}
	if driveLetter != "" {
		return driveLetter, true
	}
	assigned, err := ops.AssignPartitionDriveLetter(ctx, diskNumber, part.PartitionNumber)
	if err != nil {
		fmt.Fprintf(opts.Stderr, "kiln: warning: failed to assign drive letter to disk #%d partition %d, falling back to boot disk: %v\n", diskNumber, part.PartitionNumber, err)
		return "", false
	}
	letter := normalizeWindowsDriveLetter(assigned)
	if letter == "" {
		fmt.Fprintf(opts.Stderr, "kiln: warning: disk #%d partition %d returned invalid drive letter %q, falling back to boot disk\n", diskNumber, part.PartitionNumber, assigned)
		return "", false
	}
	return letter, true
}

func parseWindowsDriveLetterOutput(stdout string) (string, error) {
	var found string
	for line := range strings.SplitSeq(stdout, "\n") {
		line = strings.TrimSpace(line)
		if raw, ok := strings.CutPrefix(line, windowsDriveLetterMarker); ok {
			if letter := normalizeWindowsDriveLetter(raw); letter != "" {
				found = letter
			}
		}
	}
	if found == "" {
		return "", fmt.Errorf("missing valid drive letter in output %q", strings.TrimSpace(stdout))
	}
	return found, nil
}

func normalizeWindowsDriveLetter(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimRight(s, `\:`)
	if len(s) != 1 {
		return ""
	}
	c := s[0]
	if c >= 'a' && c <= 'z' {
		c -= 'a' - 'A'
	}
	if c < 'A' || c > 'Z' {
		return ""
	}
	return string(c)
}

func parseWindowsDiskAttributes(buf []byte) (offline, readOnly bool, err error) {
	if len(buf) < 16 {
		return false, false, errors.New("short GET_DISK_ATTRIBUTES response")
	}
	attrs := binary.LittleEndian.Uint64(buf[8:16])
	return attrs&windowsDiskAttrOffline != 0, attrs&windowsDiskAttrReadOnly != 0, nil
}

func parseWindowsStorageBusType(buf []byte) (string, error) {
	if len(buf) < 32 {
		return "", errors.New("short STORAGE_DEVICE_DESCRIPTOR response")
	}
	bus := binary.LittleEndian.Uint32(buf[28:32])
	switch bus {
	case windowsBusTypeUSB:
		return "USB", nil
	case windowsBusTypeFileBackedVirtual:
		return "File Backed Virtual", nil
	case 1:
		return "SCSI", nil
	case 17:
		return "NVMe", nil
	case 10:
		return "SAS", nil
	case 11:
		return "SATA", nil
	default:
		return fmt.Sprintf("BusType(%d)", bus), nil
	}
}

func parseWindowsVolumeDiskExtents(buf []byte) ([]volumeExtent, error) {
	if len(buf) < volumeExtentsHeader {
		return nil, errors.New("short VOLUME_DISK_EXTENTS response")
	}
	count := int(binary.LittleEndian.Uint32(buf[0:4]))
	maxEntries := (len(buf) - volumeExtentsHeader) / diskExtentSize
	if count > maxEntries {
		count = maxEntries
	}
	out := make([]volumeExtent, 0, count)
	for i := range count {
		off := volumeExtentsHeader + i*diskExtentSize
		diskNum := int(binary.LittleEndian.Uint32(buf[off : off+4]))
		//nolint:gosec // G115：Windows LARGE_INTEGER 字节偏移为非负 64 位整数
		startOff := int64(binary.LittleEndian.Uint64(buf[off+8 : off+16]))
		out = append(out, volumeExtent{DiskNumber: diskNum, StartingOffset: startOff})
	}
	return out, nil
}

func parseWindowsDriveLayoutEx(buf []byte) (style string, isSystem bool, parts []windowsPartitionInfo, err error) {
	if len(buf) < driveLayoutHeaderSize {
		return "", false, nil, errors.New("short DRIVE_LAYOUT_INFORMATION_EX response")
	}
	rawStyle := binary.LittleEndian.Uint32(buf[0:4])
	count := int(binary.LittleEndian.Uint32(buf[4:8]))
	mbrSignature := binary.LittleEndian.Uint32(buf[8:12])
	maxCount := (len(buf) - driveLayoutHeaderSize) / partitionEntrySize
	if count > maxCount {
		count = maxCount
	}

	for i := range count {
		off := driveLayoutHeaderSize + i*partitionEntrySize
		pStyle := binary.LittleEndian.Uint32(buf[off : off+4])
		//nolint:gosec // G115：Windows LARGE_INTEGER 字节偏移与长度为非负 64 位整数
		startOff := int64(binary.LittleEndian.Uint64(buf[off+8 : off+16]))
		//nolint:gosec // G115：Windows LARGE_INTEGER 分区长度为非负 64 位整数
		partLen := int64(binary.LittleEndian.Uint64(buf[off+16 : off+24]))
		partNum := int(binary.LittleEndian.Uint32(buf[off+24 : off+28]))
		if partLen <= 0 {
			continue
		}
		pType := "Other"
		switch pStyle {
		case partitionStyleGPT:
			guid := buf[off+32 : off+48]
			switch {
			case bytes.Equal(guid, gptTypeBasicData):
				pType = "Basic"
			case bytes.Equal(guid, gptTypeEFISystem):
				pType = "System"
				isSystem = true
			case bytes.Equal(guid, gptTypeMSR):
				pType = "Reserved"
			}
		case partitionStyleMBR:
			mbrType := buf[off+32]
			bootInd := buf[off+33]
			if mbrType == 0 {
				continue
			}
			if bootInd != 0 {
				isSystem = true
			}
			if mbrType == 0x05 || mbrType == 0x0f {
				pType = "Extended"
			} else {
				pType = "Basic"
			}
		default:
			continue
		}
		parts = append(parts, windowsPartitionInfo{
			PartitionNumber: partNum,
			StartingOffset:  startOff,
			Type:            pType,
		})
	}

	switch rawStyle {
	case partitionStyleGPT:
		return "GPT", isSystem, parts, nil
	case partitionStyleMBR:
		if mbrSignature == 0 && len(parts) == 0 {
			return "RAW", false, nil, nil
		}
		return "MBR", isSystem, parts, nil
	default:
		return "RAW", false, nil, nil
	}
}

func extractWindowsDriveLetterFromPaths(paths []string) string {
	for _, p := range paths {
		if letter := normalizeWindowsDriveLetter(p); letter != "" {
			return letter
		}
	}
	return ""
}
