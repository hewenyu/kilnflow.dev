package oci

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// TestManifestDigestWithoutHeader registry 不返回 Docker-Content-Digest 时取回内容自己计算。
func TestManifestDigestWithoutHeader(t *testing.T) {
	t.Parallel()
	body := `{"schemaVersion":2}`
	c, ft := newFakeClient(t, "", "", func(r *http.Request) reply {
		if r.Method == http.MethodHead {
			return respond(http.StatusOK, nil, "")
		}
		return respond(http.StatusOK, nil, body)
	})
	d, found, err := c.ManifestDigest(t.Context(), "v1")
	if err != nil || !found || d != Digest([]byte(body)) {
		t.Fatalf("ManifestDigest = %s, %v, %v，期望 %s", d, found, err, Digest([]byte(body)))
	}
	if ft.count(http.MethodGet, "/v2/team/app/manifests/v1") != 1 {
		t.Fatalf("应当 GET 一次 manifest：%v", ft.requests())
	}

	// GET 失败时返回 *Error
	c2, _ := newFakeClient(t, "", "", func(r *http.Request) reply {
		if r.Method == http.MethodHead {
			return respond(http.StatusOK, nil, "")
		}
		return respond(http.StatusNotFound, nil, "")
	})
	_, _, err = c2.ManifestDigest(t.Context(), "v1")
	var re *Error
	if !errors.As(err, &re) || re.Method != http.MethodGet || re.Status != http.StatusNotFound {
		t.Fatalf("err = %v，期望 GET 的 *Error", err)
	}
}

func TestPushManifest(t *testing.T) {
	t.Parallel()
	m := Manifest{MediaType: MediaTypeOCIManifest, Body: []byte(`{"schemaVersion":2}`)}
	m.Digest = Digest(m.Body)
	cases := []struct {
		name    string
		status  int
		digest  string // 响应中的 Docker-Content-Digest
		wantErr string
	}{
		{name: "201", status: http.StatusCreated, digest: m.Digest},
		{name: "200 也算成功", status: http.StatusOK},
		{name: "registry 记录的 digest 不一致", status: http.StatusCreated, digest: "sha256:other", wantErr: "不一致"},
		{name: "manifest 无效", status: http.StatusBadRequest, wantErr: "HTTP 400"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var got *http.Request
			cl, _ := newFakeClient(t, "", "", func(r *http.Request) reply {
				got = r
				return respond(c.status, hdr("Docker-Content-Digest", c.digest), "")
			})
			err := cl.PushManifest(t.Context(), m, "v1.0.0")
			if c.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v，应包含 %q", err, c.wantErr)
			}
			if got.Method != http.MethodPut || got.URL.Path != "/v2/team/app/manifests/v1.0.0" ||
				got.Header.Get("Content-Type") != MediaTypeOCIManifest || got.ContentLength != int64(len(m.Body)) {
				t.Errorf("请求 = %s %s，Content-Type %q，长度 %d", got.Method, got.URL.Path, got.Header.Get("Content-Type"), got.ContentLength)
			}
		})
	}
}

// blobRegistry 模拟上传流程：POST 返回 Location，PUT 按 status 返回；记录 PUT 请求。
type blobRegistry struct {
	mu        sync.Mutex
	location  string
	putStatus []int // 依次使用；用完后返回 201
	puts      []*http.Request
}

func (b *blobRegistry) handle(r *http.Request) reply {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch r.Method {
	case http.MethodPost:
		return respond(http.StatusAccepted, hdr("Location", b.location), "")
	case http.MethodPut:
		b.puts = append(b.puts, r)
		s := http.StatusCreated
		if len(b.putStatus) > 0 {
			s, b.putStatus = b.putStatus[0], b.putStatus[1:]
		}
		return respond(s, nil, "")
	}
	return respond(http.StatusMethodNotAllowed, nil, "")
}

func TestPushBlob(t *testing.T) {
	t.Parallel()
	content := []byte("layer-bytes")
	d := Descriptor{Digest: Digest(content), Size: int64(len(content))}
	opener := func(opens *int) func(context.Context) (io.ReadCloser, error) {
		return func(context.Context) (io.ReadCloser, error) {
			*opens++
			return io.NopCloser(strings.NewReader(string(content))), nil
		}
	}

	t.Run("相对的上传地址，保留查询参数并加上 digest", func(t *testing.T) {
		t.Parallel()
		reg := &blobRegistry{location: "/v2/team/app/blobs/uploads/abc?_state=s1"}
		c, _ := newFakeClient(t, "", "", reg.handle)
		opens := 0
		if err := c.PushBlob(t.Context(), d, opener(&opens)); err != nil {
			t.Fatal(err)
		}
		put := reg.puts[0]
		if put.URL.Host != testHost || put.URL.Path != "/v2/team/app/blobs/uploads/abc" {
			t.Fatalf("PUT %s", put.URL)
		}
		if q := put.URL.Query(); q.Get("_state") != "s1" || q.Get("digest") != d.Digest {
			t.Fatalf("PUT 的查询参数 = %s", put.URL.RawQuery)
		}
		if put.ContentLength != d.Size || put.Header.Get("Content-Type") != "application/octet-stream" || opens != 1 {
			t.Fatalf("Content-Length %d，Content-Type %q，open %d 次", put.ContentLength, put.Header.Get("Content-Type"), opens)
		}
	})

	t.Run("PUT 失败时从 POST 重新开始", func(t *testing.T) {
		t.Parallel()
		reg := &blobRegistry{location: "/v2/team/app/blobs/uploads/abc", putStatus: []int{http.StatusServiceUnavailable}}
		c, ft := newFakeClient(t, "", "", reg.handle)
		opens := 0
		if err := c.PushBlob(t.Context(), d, opener(&opens)); err != nil {
			t.Fatal(err)
		}
		if n := ft.count(http.MethodPost, "/v2/team/app/blobs/uploads/"); n != 2 || len(reg.puts) != 2 || opens != 2 {
			t.Fatalf("POST %d 次，PUT %d 次，open %d 次，期望都是 2", n, len(reg.puts), opens)
		}
	})

	t.Run("PUT 返回 4xx 不重试", func(t *testing.T) {
		t.Parallel()
		reg := &blobRegistry{location: "/v2/team/app/blobs/uploads/abc", putStatus: []int{http.StatusBadRequest}}
		c, _ := newFakeClient(t, "", "", reg.handle)
		opens := 0
		err := c.PushBlob(t.Context(), d, opener(&opens))
		var re *Error
		if !errors.As(err, &re) || re.Status != http.StatusBadRequest || re.Method != http.MethodPut || len(reg.puts) != 1 {
			t.Fatalf("err = %v，PUT %d 次", err, len(reg.puts))
		}
		if strings.Contains(re.Path, "digest") {
			t.Errorf("错误中的路径不应带查询参数：%s", re.Path)
		}
	})

	t.Run("POST 返回非 202", func(t *testing.T) {
		t.Parallel()
		c, ft := newFakeClient(t, "", "", func(*http.Request) reply {
			return respond(http.StatusNotFound, nil, `{"errors":[{"code":"NAME_UNKNOWN","message":"repo"}]}`)
		})
		err := c.PushBlob(t.Context(), d, opener(new(int)))
		var re *Error
		if !errors.As(err, &re) || re.Method != http.MethodPost || re.Status != http.StatusNotFound || len(ft.requests()) != 1 {
			t.Fatalf("err = %v，请求 %v", err, ft.requests())
		}
	})

	t.Run("没有上传地址", func(t *testing.T) {
		t.Parallel()
		reg := &blobRegistry{location: ""}
		c, _ := newFakeClient(t, "", "", reg.handle)
		err := c.PushBlob(t.Context(), d, opener(new(int)))
		if err == nil || !strings.Contains(err.Error(), "上传地址无效") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("读取 blob 失败", func(t *testing.T) {
		t.Parallel()
		reg := &blobRegistry{location: "/v2/team/app/blobs/uploads/abc"}
		c, _ := newFakeClient(t, "", "", reg.handle)
		errDisk := errors.New("disk gone")
		opens := 0
		err := c.PushBlob(t.Context(), d, func(context.Context) (io.ReadCloser, error) {
			opens++
			return nil, errDisk
		})
		if err == nil || !strings.Contains(err.Error(), "disk gone") || len(reg.puts) != 0 {
			t.Fatalf("err = %v，PUT %d 次", err, len(reg.puts))
		}
		if opens != defaultAttempts {
			t.Fatalf("open 了 %d 次，期望重试到 %d 次", opens, defaultAttempts)
		}
	})

	t.Run("凭据无效时不重试", func(t *testing.T) {
		t.Parallel()
		c, ft := newFakeClient(t, testUser, "wrong-password", basicAuthed(func(*http.Request) reply {
			return respond(http.StatusAccepted, nil, "")
		}))
		err := c.PushBlob(t.Context(), d, opener(new(int)))
		if !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("err = %v", err)
		}
		if n := ft.count(http.MethodPost, "/v2/team/app/blobs/uploads/"); n != 2 {
			t.Fatalf("POST %d 次，期望 2 次（质询一次，认证后一次）", n)
		}
	})
}

// TestCredentialsOnlySentToRegistry 上传地址指向其他主机（例如对象存储）时不带 Authorization。
func TestCredentialsOnlySentToRegistry(t *testing.T) {
	t.Parallel()
	content := []byte("blob")
	d := Descriptor{Digest: Digest(content), Size: int64(len(content))}
	var storagePut *http.Request
	c, _ := newFakeClient(t, testUser, testPass, basicAuthed(func(r *http.Request) reply {
		switch {
		case r.URL.Host == "storage.example.com":
			storagePut = r
			return respond(http.StatusCreated, nil, "")
		case r.Method == http.MethodPost:
			return respond(http.StatusAccepted, hdr("Location", "https://storage.example.com/upload/1?sig=xyz"), "")
		}
		return respond(http.StatusNotFound, nil, "")
	}))
	err := c.PushBlob(t.Context(), d, func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(string(content))), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if storagePut == nil {
		t.Fatal("没有向对象存储上传")
	}
	if h := storagePut.Header.Get("Authorization"); h != "" {
		t.Fatalf("凭据被发送到了其他主机：%q", h)
	}
	if q := storagePut.URL.Query(); q.Get("sig") != "xyz" || q.Get("digest") != d.Digest {
		t.Fatalf("上传地址的查询参数 = %s", storagePut.URL.RawQuery)
	}
}

// TestCredentialsNotSentOverHTTP https 的 registry 返回非本机的 http 上传地址时直接拒绝（不能把 blob 和凭据经明文发出去）。
func TestCredentialsNotSentOverHTTP(t *testing.T) {
	t.Parallel()
	content := []byte("blob")
	d := Descriptor{Digest: Digest(content), Size: int64(len(content))}
	var plainPut *http.Request
	c, _ := newFakeClient(t, testUser, testPass, func(r *http.Request) reply {
		switch {
		case r.URL.Scheme == "http":
			plainPut = r
			return respond(http.StatusCreated, nil, "")
		case r.Header.Get("Authorization") == "":
			return respond(http.StatusUnauthorized, hdr("WWW-Authenticate", `Basic realm="test"`), "")
		case r.Method == http.MethodPost:
			return respond(http.StatusAccepted, hdr("Location", "http://"+testHost+"/upload/1"), "")
		}
		return respond(http.StatusNotFound, nil, "")
	})
	err := c.PushBlob(t.Context(), d, func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(string(content))), nil
	})
	if err == nil || !strings.Contains(err.Error(), "必须是 https") {
		t.Fatalf("err = %v，期望拒绝非本机的 http 上传地址", err)
	}
	if plainPut != nil {
		t.Fatal("不应向明文地址发送内容")
	}
}

// TestPushAndPendingTagsErrors 推送流程中任一步出错时，错误说明是哪一步、哪个对象。
func TestPushAndPendingTagsErrors(t *testing.T) {
	t.Parallel()
	layer := []byte("layer")
	mf := []byte(`{"schemaVersion":2}`)
	img := &Image{
		Blobs:     []Descriptor{{Digest: Digest(layer), Size: int64(len(layer))}},
		Manifests: []Manifest{{MediaType: MediaTypeOCIManifest, Digest: Digest(mf), Size: int64(len(mf)), Body: mf}},
	}
	img.Root = img.Manifests[0].Descriptor
	open := func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(string(layer))), nil
	}
	forbidden := func(*http.Request) reply { return respond(http.StatusForbidden, nil, "") }

	t.Run("查询 blob 失败", func(t *testing.T) {
		t.Parallel()
		c, _ := newFakeClient(t, "", "", forbidden)
		_, err := Push(t.Context(), c, img, open)
		if err == nil || !strings.Contains(err.Error(), "查询 blob "+img.Blobs[0].Digest) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("上传 blob 失败", func(t *testing.T) {
		t.Parallel()
		c, _ := newFakeClient(t, "", "", func(r *http.Request) reply {
			if r.Method == http.MethodHead {
				return respond(http.StatusNotFound, nil, "")
			}
			return respond(http.StatusForbidden, nil, "")
		})
		st, err := Push(t.Context(), c, img, open)
		if err == nil || !strings.Contains(err.Error(), "上传 blob "+img.Blobs[0].Digest) || st.Uploaded != 0 {
			t.Fatalf("err = %v，stats = %+v", err, st)
		}
	})
	t.Run("推送 manifest 失败", func(t *testing.T) {
		t.Parallel()
		c, _ := newFakeClient(t, "", "", func(r *http.Request) reply {
			switch r.Method {
			case http.MethodHead:
				return respond(http.StatusNotFound, nil, "")
			case http.MethodPost:
				return respond(http.StatusAccepted, hdr("Location", "/v2/team/app/blobs/uploads/1"), "")
			case http.MethodPut:
				if strings.Contains(r.URL.Path, "/blobs/") {
					return respond(http.StatusCreated, nil, "")
				}
			}
			return respond(http.StatusBadRequest, nil, "MANIFEST_INVALID")
		})
		st, err := Push(t.Context(), c, img, open)
		if err == nil || !strings.Contains(err.Error(), "推送 manifest "+img.Root.Digest) {
			t.Fatalf("err = %v", err)
		}
		if st.Uploaded != 1 || st.Bytes != int64(len(layer)) {
			t.Fatalf("失败前已上传的统计 = %+v", st)
		}
	})
	t.Run("查询 tag 失败", func(t *testing.T) {
		t.Parallel()
		c, _ := newFakeClient(t, "", "", forbidden)
		pending, err := PendingTags(t.Context(), c, []string{"v1"}, img.Root.Digest)
		if err == nil || !strings.Contains(err.Error(), "查询 tag v1") || pending != nil {
			t.Fatalf("pending = %v，err = %v", pending, err)
		}
	})
}

// TestRedirectCredentials registry 返回重定向时：不能从 https 降级到 http，
// 跳到其他 origin（跨端口、子域名）时不带凭据，同源的 https 跳转照常带凭据。
func TestRedirectCredentials(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		target   string
		wantErr  bool
		wantAuth bool
	}{
		{name: "同主机降级到 http", target: "http://" + testHost + "/redirected", wantErr: true},
		{name: "跨端口", target: "https://" + testHost + ":8443/redirected"},
		{name: "子域名", target: "https://cdn." + testHost + "/redirected"},
		{name: "其他主机", target: "https://storage.example.com/redirected"},
		{name: "同源 https", target: "https://" + testHost + "/redirected", wantAuth: true},
		{name: "同源 https（显式默认端口）", target: "https://" + testHost + ":443/redirected", wantAuth: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var hops []*http.Request
			c, _ := newFakeClient(t, testUser, testPass, func(r *http.Request) reply {
				if r.URL.Path == "/redirected" {
					mu.Lock()
					hops = append(hops, r)
					mu.Unlock()
					return respond(http.StatusNotFound, nil, "")
				}
				if r.Header.Get("Authorization") == "" {
					return respond(http.StatusUnauthorized, hdr("WWW-Authenticate", `Basic realm="test"`), "")
				}
				return respond(http.StatusFound, hdr("Location", tc.target), "")
			})
			err := c.Ping(t.Context())
			if tc.wantErr != (err != nil) {
				t.Fatalf("Ping 的错误 = %v，期望出错 %v", err, tc.wantErr)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, h := range hops {
				if h.URL.Scheme == "http" {
					t.Fatalf("不应跟随到 http：%s（Authorization %q）", h.URL, h.Header.Get("Authorization"))
				}
				if got := h.Header.Get("Authorization") != ""; got != tc.wantAuth {
					t.Errorf("跳转到 %s 时带凭据 = %v，期望 %v", h.URL, got, tc.wantAuth)
				}
			}
			if !tc.wantErr && len(hops) == 0 {
				t.Fatal("没有跟随重定向")
			}
		})
	}
}

// TestTokenRedirectDowngrade token 地址把 https 重定向到 http 时不跟随，用户名密码不会以明文发出。
func TestTokenRedirectDowngrade(t *testing.T) {
	t.Parallel()
	c, ft := newFakeClient(t, testUser, testPass, func(r *http.Request) reply {
		switch {
		case r.URL.Host == "auth.example.com" && r.URL.Scheme == "https":
			return respond(http.StatusFound, hdr("Location", "http://auth.example.com/token"), "")
		case r.URL.Host == "auth.example.com":
			return respond(http.StatusOK, nil, `{"token":"leaked"}`)
		}
		return respond(http.StatusUnauthorized, hdr("WWW-Authenticate", `Bearer realm="https://auth.example.com/token"`), "")
	})
	if err := c.Ping(t.Context()); err == nil {
		t.Fatal("token 地址降级到 http 时应该失败")
	}
	for _, r := range ft.reqs {
		if r.URL.Scheme == "http" {
			t.Fatalf("不应跟随到 http：%s（Authorization %q）", r.URL, r.Header.Get("Authorization"))
		}
	}
}

// TestRedirectKeepsCallerPolicy 调用方的重定向策略仍然生效。
func TestRedirectKeepsCallerPolicy(t *testing.T) {
	t.Parallel()
	name, err := ParseName(testHost + "/team/app")
	if err != nil {
		t.Fatal(err)
	}
	ft := &fakeTransport{handle: func(r *http.Request) reply {
		return respond(http.StatusFound, hdr("Location", "https://"+testHost+"/redirected"), "")
	}}
	stop := errors.New("调用方禁止重定向")
	hc := &http.Client{Transport: ft, CheckRedirect: func(*http.Request, []*http.Request) error { return stop }}
	c := NewClient(name, "", "", hc)
	c.backoff = 0
	if err := c.Ping(t.Context()); err == nil || !strings.Contains(err.Error(), stop.Error()) {
		t.Fatalf("Ping 的错误 = %v，期望来自调用方的重定向策略", err)
	}
	for _, r := range ft.requests() {
		if strings.HasSuffix(r, "/redirected") {
			t.Fatalf("调用方禁止重定向时不应跟随：%v", ft.requests())
		}
	}
}

// 换取 token 的服务回显 Basic Authorization（含 base64 编码）时，错误信息中不能出现密码或这段编码。
func TestTokenServiceEchoesBasicAuth(t *testing.T) {
	t.Parallel()
	content := []byte("blob")
	d := Descriptor{Digest: Digest(content), Size: int64(len(content))}
	basic := base64.StdEncoding.EncodeToString([]byte(testUser + ":" + testPass))
	c, _ := newFakeClient(t, testUser, testPass, func(r *http.Request) reply {
		if r.URL.Path == "/token" {
			// 故意把收到的 Authorization（Basic …）回显在响应体中
			return respond(http.StatusInternalServerError, nil, "bad credentials: "+r.Header.Get("Authorization"))
		}
		return respond(http.StatusUnauthorized, hdr("WWW-Authenticate", `Bearer realm="https://`+testHost+`/token",service="test"`), "")
	})
	err := c.PushBlob(t.Context(), d, func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(string(content))), nil
	})
	if err == nil {
		t.Fatal("应返回错误")
	}
	for _, secret := range []string{testPass, basic} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("错误中泄露了凭据 %q：%v", secret, err)
		}
	}
}
