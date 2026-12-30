package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

const (
	// DefaultCacheDiskDeviceName 是挂载持久化缓存盘时的默认设备名。
	DefaultCacheDiskDeviceName = cloud.DefaultCacheDiskDeviceName

	defaultGCPDisksMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/disks/?recursive=true"
	defaultMetadataTimeout     = 5 * time.Second
	defaultCacheDiskWait       = 30 * time.Second
	defaultCacheDiskPoll       = time.Second
	metadataMaxBodyBytes       = 1 << 20

	linuxCacheMountDir    = "/var/lib/kiln-cache"
	linuxCacheDir         = "/var/lib/kiln-cache/kiln"
	linuxDockerRootDir    = "/var/lib/kiln-cache/docker"
	linuxDockerDaemonJSON = "/etc/docker/daemon.json"
	linuxCacheDiskLabel   = "kiln-cache"

	windowsCacheDiskLabel = "KILN-CACHE"
	windowsCacheProbeFile = ".kiln-cache-probe"
)

// CacheDiskOptions 控制缓存数据盘探测、挂载与自愈行为。
type CacheDiskOptions struct {
	Cloud        string
	DeviceName   string
	SizeGB       int64
	MetadataURL  string
	HTTPClient   *http.Client
	WaitTimeout  time.Duration
	PollInterval time.Duration
	Stderr       io.Writer
}

func (o CacheDiskOptions) normalized() CacheDiskOptions {
	o.Cloud = strings.ToLower(strings.TrimSpace(o.Cloud))
	o.DeviceName = cmp.Or(strings.TrimSpace(o.DeviceName), DefaultCacheDiskDeviceName)
	o.MetadataURL = cmp.Or(strings.TrimSpace(o.MetadataURL), defaultGCPDisksMetadataURL)
	if o.WaitTimeout <= 0 {
		o.WaitTimeout = defaultCacheDiskWait
	}
	if o.PollInterval <= 0 {
		o.PollInterval = defaultCacheDiskPoll
	}
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	return o
}

// PrepareCacheDisk 探测、初始化或自愈云端持久化缓存数据盘，返回可用的 KILN_CACHE_DIR；
// 任何可降级错误都会向 Stderr 输出告警并返回空字符串，由调用方安全回退系统盘。
func PrepareCacheDisk(ctx context.Context, opts CacheDiskOptions) string {
	opts = opts.normalized()
	if opts.Cloud != string(cloud.KindGCP) {
		fmt.Fprintf(opts.Stderr, "kiln: warning: unsupported cloud %q for cache disk setup, falling back to boot disk\n", opts.Cloud)
		return ""
	}
	return preparePlatformCacheDisk(ctx, opts)
}

type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty integer value")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		v, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return err
		}
		*f = flexInt(v)
		return nil
	}
	v, err := strconv.Atoi(string(trimmed))
	if err != nil {
		return err
	}
	*f = flexInt(v)
	return nil
}

type gceMetaDisk struct {
	Index      *flexInt `json:"index"`
	Boot       bool     `json:"boot"`
	DeviceName string   `json:"deviceName"`
}

type gceDiskMetaResult struct {
	Available         bool
	NonBootCount      int
	MatchedCount      int
	SingleGCEDataDisk bool
}

func queryGCEMetadataDisks(ctx context.Context, rawURL, expectedDeviceName string, client *http.Client) (gceDiskMetaResult, error) {
	if client == nil {
		client = &http.Client{Transport: &http.Transport{Proxy: nil}}
	}
	reqCtx, cancel := context.WithTimeout(ctx, defaultMetadataTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return gceDiskMetaResult{}, err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := client.Do(req)
	if err != nil {
		return gceDiskMetaResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, metadataMaxBodyBytes))
	if err != nil {
		return gceDiskMetaResult{}, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return gceDiskMetaResult{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var disks []gceMetaDisk
	if err := json.Unmarshal(body, &disks); err != nil {
		return gceDiskMetaResult{}, err
	}

	res := gceDiskMetaResult{Available: true}
	for _, d := range disks {
		if d.Index == nil || int(*d.Index) == 0 || d.Boot {
			continue
		}
		res.NonBootCount++
		if d.DeviceName == expectedDeviceName {
			res.MatchedCount++
		}
	}
	res.SingleGCEDataDisk = res.NonBootCount == 1 && res.MatchedCount == 1
	return res, nil
}
