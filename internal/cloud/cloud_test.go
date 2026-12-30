package cloud

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
)

type stubDriver struct {
	kind Kind
}

func (s stubDriver) Kind() Kind { return s.kind }
func (s stubDriver) ValidateProviderConfig(_, _ []byte) (string, error) {
	return "", nil
}
func (s stubDriver) ValidateTemplateConfig(_ []byte) error { return nil }
func (s stubDriver) Open(_, _ []byte) (Provider, error)    { return nil, nil }

func TestCloudErrorMatching(t *testing.T) {
	t.Parallel()

	cause := errors.New("底层连接重置")
	ce := &CloudError{Kind: ErrStockout, Message: "所有可用区资源不足", Err: cause}
	wrapped := fmt.Errorf("创建实例失败：%w", ce)

	if !errors.Is(ce, ErrStockout) {
		t.Fatalf("期望 errors.Is(ce, ErrStockout) 为 true")
	}
	if !errors.Is(wrapped, ErrStockout) {
		t.Fatalf("期望 errors.Is(wrapped, ErrStockout) 为 true")
	}
	if !errors.Is(wrapped, &CloudError{Kind: ErrStockout}) {
		t.Fatalf("期望 errors.Is(wrapped, &CloudError{Kind: ErrStockout}) 为 true")
	}
	if !errors.Is(wrapped, cause) {
		t.Fatalf("期望 errors.Is(wrapped, cause) 为 true")
	}
	if errors.Is(wrapped, ErrAuth) {
		t.Fatalf("期望 errors.Is(wrapped, ErrAuth) 为 false")
	}
	if !IsKind(wrapped, ErrStockout) {
		t.Fatalf("期望 IsKind(wrapped, ErrStockout) 为 true")
	}
	if IsKind(wrapped, ErrQuota) {
		t.Fatalf("期望 IsKind(wrapped, ErrQuota) 为 false")
	}
	if !IsKind(ErrTransient, ErrTransient) {
		t.Fatalf("期望直接传入 ErrorKind 时 IsKind 为 true")
	}
	if IsKind(nil, ErrTransient) {
		t.Fatalf("期望 nil 错误时 IsKind 为 false")
	}

	outer := &CloudError{Kind: ErrStockout, Message: "外层耗尽", Err: &CloudError{Kind: ErrQuota, Message: "内层配额"}}
	if !IsKind(outer, ErrStockout) || IsKind(outer, ErrQuota) {
		t.Fatalf("期望 IsKind 以外层 CloudError 为准")
	}

	diskErr := fmt.Errorf("挂盘失败：%w", &CloudError{Kind: ErrDiskInUse, Message: "磁盘占用中"})
	if !errors.Is(diskErr, ErrDiskInUse) || !IsKind(diskErr, ErrDiskInUse) || IsKind(diskErr, ErrNotFound) {
		t.Fatalf("ErrDiskInUse 分类匹配异常：%v", diskErr)
	}
	if ErrDiskInUse.Error() != "disk_in_use" {
		t.Fatalf("ErrDiskInUse.Error() = %q，期望 disk_in_use", ErrDiskInUse.Error())
	}
}

func TestCloudErrorString(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  *CloudError
		want string
	}{
		{
			name: "仅分类",
			err:  &CloudError{Kind: ErrNotFound},
			want: "not_found",
		},
		{
			name: "分类与说明",
			err:  &CloudError{Kind: ErrAuth, Message: "令牌无效"},
			want: "auth：令牌无效",
		},
		{
			name: "分类与底层错误",
			err:  &CloudError{Kind: ErrTransient, Err: context.DeadlineExceeded},
			want: "transient：context deadline exceeded",
		},
		{
			name: "完整信息",
			err:  &CloudError{Kind: ErrInvalidConfig, Message: "缺少项目", Err: errors.New("project_id 为空")},
			want: "invalid_config：缺少项目：project_id 为空",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.err.Error(); got != tc.want {
				t.Fatalf("Error() = %q，期望 %q", got, tc.want)
			}
		})
	}
}

func TestRegistry(t *testing.T) {
	t.Parallel()

	var nilReg *Registry
	if _, ok := nilReg.Get(KindGCP); ok {
		t.Fatalf("nil Registry.Get 应返回 false")
	}
	if kinds := nilReg.Kinds(); kinds != nil {
		t.Fatalf("nil Registry.Kinds 应返回 nil，实际 %v", kinds)
	}

	reg := NewRegistry(nil, stubDriver{kind: Kind("aws")}, stubDriver{kind: KindGCP})
	if got, want := reg.Kinds(), []Kind{Kind("aws"), KindGCP}; !slices.Equal(got, want) {
		t.Fatalf("Kinds() = %v，期望 %v", got, want)
	}
	d, ok := reg.Get(KindGCP)
	if !ok || d == nil || d.Kind() != KindGCP {
		t.Fatalf("Get(KindGCP) = (%v, %v)，期望命中 gcp", d, ok)
	}
	if _, ok := reg.Get(Kind("azure")); ok {
		t.Fatalf("未注册的驱动不应命中")
	}
}

type legacyProvider struct {
	testErr error
}

func (l legacyProvider) Kind() Kind { return KindGCP }
func (l legacyProvider) TestConnection(context.Context) error {
	return l.testErr
}

func (l legacyProvider) CreateInstance(context.Context, CreateSpec) (CreateResult, error) {
	return CreateResult{}, nil
}
func (l legacyProvider) DeleteInstance(context.Context, DeleteSpec) error { return nil }
func (l legacyProvider) ListInstances(context.Context, ListFilter) ([]RemoteInstance, error) {
	return nil, nil
}

func TestDiagnoseConnectionFallback(t *testing.T) {
	t.Parallel()

	rep, err := DiagnoseConnection(t.Context(), legacyProvider{})
	if err != nil || !rep.OK || !slices.Equal(rep.Verified, []string{"connection"}) {
		t.Fatalf("回退成功诊断异常：rep=%+v err=%v", rep, err)
	}

	wantErr := &CloudError{Kind: ErrAuth, Message: "凭据无效"}
	rep, err = DiagnoseConnection(t.Context(), legacyProvider{testErr: wantErr})
	if !errors.Is(err, wantErr) || rep.OK || rep.ErrorMessage == "" || len(rep.Checks) != 1 || rep.Checks[0].Status != CheckStatusFailed {
		t.Fatalf("回退失败诊断异常：rep=%+v err=%v", rep, err)
	}
}

type customCacheDiskDriver struct {
	Driver
	cfg TemplateCacheConfig
}

func (d customCacheDiskDriver) ParseTemplateCacheConfig([]byte) TemplateCacheConfig {
	return d.cfg
}

func TestParseTemplateCacheConfig(t *testing.T) {
	t.Parallel()

	custom := customCacheDiskDriver{
		Driver: stubDriver{kind: Kind("aws")},
		cfg: TemplateCacheConfig{
			DiskType: "gp3",
			Zones:    []string{"us-east-1a"},
		},
	}
	if got := ParseTemplateCacheConfig(custom, []byte(`{"zones":["ignored"]}`)); got.DiskType != "gp3" || !slices.Equal(got.Zones, []string{"us-east-1a"}) {
		t.Fatalf("实现 CacheDiskDriver 时应直接委托驱动：got=%+v", got)
	}

	plain := stubDriver{kind: KindGCP}
	gotEmpty := ParseTemplateCacheConfig(plain, []byte(`{"zones":[" us-central1-a ","","us-central1-a","us-central1-b"]}`))
	if gotEmpty.DiskType != "" || !slices.Equal(gotEmpty.Zones, []string{"us-central1-a", "us-central1-b"}) {
		t.Fatalf("未实现 CacheDiskDriver 时不应硬编码厂商默认盘型：got=%+v", gotEmpty)
	}

	gotFallback := ParseTemplateCacheConfig(nil, []byte(`{"disk_type":" io2 ","zones":["z1","z1","z2"]}`))
	if gotFallback.DiskType != "io2" || !slices.Equal(gotFallback.Zones, []string{"z1", "z2"}) {
		t.Fatalf("nil 驱动应按通用 JSON 解析 disk_type 与去重 zones：got=%+v", gotFallback)
	}

	gotOverride := ParseTemplateCacheConfig(plain, []byte(`{"disk_type":"gp2","cache_disk_type":" gp3 ","zones":["z1"]}`))
	if gotOverride.DiskType != "gp3" || !slices.Equal(gotOverride.Zones, []string{"z1"}) {
		t.Fatalf("cache_disk_type 应优先于 disk_type：got=%+v", gotOverride)
	}

	gotInvalid := ParseTemplateCacheConfig(nil, []byte(`{invalid`))
	if gotInvalid.DiskType != "" || len(gotInvalid.Zones) != 0 {
		t.Fatalf("非法 JSON 应返回空配置：got=%+v", gotInvalid)
	}
}
