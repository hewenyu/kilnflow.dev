package runner

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

const (
	defaultGCPPreemptURL        = "http://metadata.google.internal/computeMetadata/v1/instance/preempted?wait_for_change=true"
	defaultPreemptPollTimeout   = 65 * time.Second
	defaultPreemptRetryInterval = time.Second
	preemptMaxBodyBytes         = 256
)

type preemptWatcher struct {
	url           string
	client        *http.Client
	pollTimeout   time.Duration
	retryInterval time.Duration
	log           *slog.Logger
}

func newGCPPreemptWatcher(rawURL string, retryInterval time.Duration, log *slog.Logger) *preemptWatcher {
	if rawURL == "" {
		rawURL = defaultGCPPreemptURL
	}
	if retryInterval <= 0 {
		retryInterval = defaultPreemptRetryInterval
	}
	return &preemptWatcher{
		url:           rawURL,
		client:        &http.Client{Transport: &http.Transport{Proxy: nil}},
		pollTimeout:   defaultPreemptPollTimeout,
		retryInterval: retryInterval,
		log:           log,
	}
}

// watch 持续轮询 GCP 实例抢占元数据接口，收到 TRUE 时返回 true，ctx 取消时返回 false。
func (w *preemptWatcher) watch(ctx context.Context) bool {
	var lastETag string
	for ctx.Err() == nil {
		preempted, nextETag, wait := w.pollOnce(ctx, lastETag)
		if preempted {
			return true
		}
		if nextETag != "" {
			lastETag = nextETag
		}
		if wait && ctx.Err() == nil {
			runnerkit.SleepCtx(ctx, w.retryInterval)
		}
	}
	return false
}

func (w *preemptWatcher) pollOnce(ctx context.Context, lastETag string) (preempted bool, etag string, shouldWait bool) {
	reqURL := w.requestURL(lastETag)
	reqCtx, cancel := context.WithTimeout(ctx, w.pollTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		w.log.Warn("构造抢占检测请求失败", "err", err)
		return false, "", true
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := w.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			w.log.Debug("查询 GCP 抢占元数据失败，稍后重试", "err", err)
		}
		return false, "", true
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, preemptMaxBodyBytes))
	_ = resp.Body.Close()

	if readErr != nil || resp.StatusCode != http.StatusOK {
		if ctx.Err() == nil {
			w.log.Debug("GCP 抢占元数据响应异常，稍后重试", "status", resp.StatusCode, "err", readErr)
		}
		return false, "", true
	}
	if strings.EqualFold(strings.TrimSpace(string(body)), "TRUE") {
		return true, "", false
	}
	nextETag := strings.TrimSpace(resp.Header.Get("ETag"))
	// 仅在启用 wait_for_change 且服务端返回了新 ETag 时立即挂起下一次长轮询，否则等待间隔避免空转。
	if nextETag != "" && nextETag != lastETag && strings.Contains(w.url, "wait_for_change=true") {
		return false, nextETag, false
	}
	return false, nextETag, true
}

func (w *preemptWatcher) requestURL(lastETag string) string {
	if lastETag == "" || !strings.Contains(w.url, "wait_for_change=true") {
		return w.url
	}
	u, err := url.Parse(w.url)
	if err != nil {
		return w.url
	}
	q := u.Query()
	q.Set("last_etag", lastETag)
	u.RawQuery = q.Encode()
	return u.String()
}
