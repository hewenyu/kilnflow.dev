package runner

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newFakeGCEMetadataServer(t *testing.T, status int, body string, checkHeader bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkHeader && r.Header.Get("Metadata-Flavor") != "Google" {
			t.Errorf("缺少 Metadata-Flavor: Google 请求头，实际 %q", r.Header.Get("Metadata-Flavor"))
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
}

func TestQueryGCEMetadataDisks(t *testing.T) {
	t.Parallel()

	t.Run("多盘数组正确解析数字与字符串 index", func(t *testing.T) {
		t.Parallel()
		// 复现 Issue #88 真实 GCE 响应：index:0 系统盘 + index:1 数据盘数组
		srv := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": 0, "boot": true, "deviceName": "persistent-disk-0"},
			{"index": 1, "boot": false, "deviceName": "kiln-cache"}
		]`, true)
		defer srv.Close()

		res, err := queryGCEMetadataDisks(t.Context(), srv.URL, "kiln-cache", srv.Client())
		if err != nil {
			t.Fatalf("queryGCEMetadataDisks 失败：%v", err)
		}
		if !res.Available || res.NonBootCount != 1 || res.MatchedCount != 1 || !res.SingleGCEDataDisk {
			t.Fatalf("res = %+v，期望 Available=true NonBoot=1 Matched=1 Single=true", res)
		}

		srvStr := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": "0", "deviceName": "boot-disk"},
			{"index": "1", "boot": false, "deviceName": "kiln-cache"}
		]`, true)
		defer srvStr.Close()

		resStr, err := queryGCEMetadataDisks(t.Context(), srvStr.URL, "kiln-cache", srvStr.Client())
		if err != nil {
			t.Fatalf("字符串 index 解析失败：%v", err)
		}
		if !resStr.SingleGCEDataDisk || resStr.MatchedCount != 1 {
			t.Fatalf("字符串 index res = %+v", resStr)
		}
	})

	t.Run("多块非启动盘时 SingleGCEDataDisk 为 false", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": 0, "boot": true, "deviceName": "boot"},
			{"index": 1, "boot": false, "deviceName": "kiln-cache"},
			{"index": 2, "boot": false, "deviceName": "extra-data"}
		]`, true)
		defer srv.Close()

		res, err := queryGCEMetadataDisks(t.Context(), srv.URL, "kiln-cache", srv.Client())
		if err != nil {
			t.Fatalf("queryGCEMetadataDisks 失败：%v", err)
		}
		if res.NonBootCount != 2 || res.MatchedCount != 1 || res.SingleGCEDataDisk {
			t.Fatalf("res = %+v，期望 NonBoot=2 Matched=1 Single=false", res)
		}
	})

	t.Run("deviceName 不匹配返回 MatchedCount 0", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": 0, "boot": true, "deviceName": "kiln-cache"},
			{"index": 1, "boot": false, "deviceName": "other-disk"}
		]`, true)
		defer srv.Close()

		res, err := queryGCEMetadataDisks(t.Context(), srv.URL, "kiln-cache", srv.Client())
		if err != nil {
			t.Fatalf("queryGCEMetadataDisks 失败：%v", err)
		}
		if !res.Available || res.NonBootCount != 1 || res.MatchedCount != 0 || res.SingleGCEDataDisk {
			t.Fatalf("res = %+v，期望 Available=true NonBoot=1 Matched=0 Single=false", res)
		}
	})

	t.Run("非 2xx 或非法 JSON 返回错误", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"500 状态码", http.StatusInternalServerError, `error`},
			{"非法 JSON", http.StatusOK, `{not-json`},
			{"非数组 JSON", http.StatusOK, `{"index":1}`},
			{"非法 index 类型", http.StatusOK, `[{"index":[0,1],"boot":false,"deviceName":"kiln-cache"}]`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := newFakeGCEMetadataServer(t, tc.status, tc.body, false)
				defer srv.Close()
				if _, err := queryGCEMetadataDisks(t.Context(), srv.URL, "kiln-cache", srv.Client()); err == nil {
					t.Fatalf("期望返回错误")
				}
			})
		}
	})
}
