package cas

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"
)

func TestParseContentEncoding(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		values   []string
		wantZstd bool
		wantOK   bool
	}{
		{name: "空头", values: nil, wantZstd: false, wantOK: true},
		{name: "空字符串", values: []string{"  "}, wantZstd: false, wantOK: true},
		{name: "identity", values: []string{"identity"}, wantZstd: false, wantOK: true},
		{name: "大小写混合 identity", values: []string{" Identity "}, wantZstd: false, wantOK: true},
		{name: "zstd", values: []string{"zstd"}, wantZstd: true, wantOK: true},
		{name: "大写 ZSTD", values: []string{" ZSTD "}, wantZstd: true, wantOK: true},
		{name: "未知编码 gzip", values: []string{"gzip"}, wantZstd: false, wantOK: false},
		{name: "多重编码拒绝", values: []string{"zstd, gzip"}, wantZstd: false, wantOK: false},
		{name: "多行头拒绝", values: []string{"zstd", "identity"}, wantZstd: false, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotZstd, gotOK := ParseContentEncoding(tc.values)
			if gotZstd != tc.wantZstd || gotOK != tc.wantOK {
				t.Fatalf("ParseContentEncoding(%v) = (%v, %v)，期望 (%v, %v)", tc.values, gotZstd, gotOK, tc.wantZstd, tc.wantOK)
			}
		})
	}
}

func TestAcceptsZstd(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		values []string
		want   bool
	}{
		{name: "空头", values: nil, want: false},
		{name: "仅 gzip", values: []string{"gzip, deflate"}, want: false},
		{name: "仅 zstd", values: []string{"zstd"}, want: true},
		{name: "多编码含 zstd", values: []string{"gzip, ZSTD;q=0.8"}, want: true},
		{name: "显式拒绝 q=0", values: []string{"zstd;q=0, gzip"}, want: false},
		{name: "显式拒绝 q=0.0", values: []string{"zstd;q=0.0"}, want: false},
		{name: "非法权重不接受", values: []string{"zstd;q=abc"}, want: false},
		{name: "多行头接受", values: []string{"gzip", "zstd"}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := AcceptsZstd(tc.values); got != tc.want {
				t.Fatalf("AcceptsZstd(%v) = %v，期望 %v", tc.values, got, tc.want)
			}
		})
	}
}

func TestCompressDecompressZstdRoundTrip(t *testing.T) {
	t.Parallel()
	raw := bytes.Repeat([]byte("kiln-zstd-roundtrip-line\n"), 256)
	comp, err := CompressZstd(raw)
	if err != nil {
		t.Fatalf("CompressZstd：%v", err)
	}
	if len(comp) >= len(raw) {
		t.Fatalf("可压缩数据压缩后长度 %d >= 原文 %d", len(comp), len(raw))
	}

	got, err := DecompressZstd(comp, int64(len(raw)))
	if err != nil {
		t.Fatalf("精确上限 DecompressZstd：%v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatal("解压结果与原文不一致")
	}

	if _, err := DecompressZstd(comp, int64(len(raw)-1)); !errors.Is(err, ErrDecompressedTooLarge) {
		t.Fatalf("超限解压 = %v，期望 ErrDecompressedTooLarge", err)
	}
	if _, err := DecompressZstd(nil, 1024); !errors.Is(err, ErrInvalidZstdStream) {
		t.Fatalf("空切片解压 = %v，期望 ErrInvalidZstdStream", err)
	}
	if _, err := DecompressZstd([]byte("not-a-zstd-frame"), 1024); !errors.Is(err, ErrInvalidZstdStream) {
		t.Fatalf("损坏流解压 = %v，期望 ErrInvalidZstdStream", err)
	}
	withTrailing := append(append([]byte(nil), comp...), []byte("garbage")...)
	if _, err := DecompressZstd(withTrailing, int64(len(raw)*2)); !errors.Is(err, ErrInvalidZstdStream) {
		t.Fatalf("尾部带垃圾解压 = %v，期望 ErrInvalidZstdStream", err)
	}
}

func TestCompressZstdIfSmaller(t *testing.T) {
	t.Parallel()

	t.Run("低于阈值不压缩", func(t *testing.T) {
		t.Parallel()
		small := bytes.Repeat([]byte("a"), MinZstdBytes-1)
		out, ok, err := CompressZstdIfSmaller(bytes.NewReader(small), int64(len(small)))
		if err != nil || ok || out != nil {
			t.Fatalf("低于阈值结果 = (%d, %v, %v)，期望 (nil, false, nil)", len(out), ok, err)
		}
	})

	t.Run("可压缩数据启用压缩", func(t *testing.T) {
		t.Parallel()
		raw := bytes.Repeat([]byte("kiln-cas-compressible-block-"), 512)
		out, ok, err := CompressZstdIfSmaller(bytes.NewReader(raw), int64(len(raw)))
		if err != nil || !ok || len(out) >= len(raw) {
			t.Fatalf("可压缩数据结果 = (len=%d, ok=%v, err=%v)", len(out), ok, err)
		}
		got, err := DecompressZstd(out, int64(len(raw)))
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("解压往返校验失败：err=%v", err)
		}
	})

	t.Run("不可压缩数据回退原文", func(t *testing.T) {
		t.Parallel()
		randomData := make([]byte, 16<<10)
		if _, err := rand.Read(randomData); err != nil {
			t.Fatal(err)
		}
		out, ok, err := CompressZstdIfSmaller(bytes.NewReader(randomData), int64(len(randomData)))
		if err != nil || ok || out != nil {
			t.Fatalf("随机数据不应压缩：len=%d, ok=%v, err=%v", len(out), ok, err)
		}
	})
}

func TestBoundedZstdReaderCompressionBombAndEmpty(t *testing.T) {
	t.Parallel()
	// 构造高压缩比炸弹：16 MiB 全零压缩后仅约 1 KiB
	const bombSize = 16 << 20
	bomb, err := CompressZstd(make([]byte, bombSize))
	if err != nil {
		t.Fatalf("构造压缩炸弹失败：%v", err)
	}
	if len(bomb) > 4<<10 {
		t.Fatalf("压缩炸弹压缩体异常过大：%d", len(bomb))
	}

	const limit = 64 << 10
	zr, err := NewBoundedZstdReader(bytes.NewReader(bomb), limit)
	if err != nil {
		t.Fatalf("NewBoundedZstdReader：%v", err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if !errors.Is(err, ErrDecompressedTooLarge) {
		t.Fatalf("压缩炸弹解压 = %v，期望 ErrDecompressedTooLarge", err)
	}
	if int64(len(out)) > limit {
		t.Fatalf("超限前读取字节数 %d 超过上限 %d", len(out), limit)
	}

	if _, err := DecompressZstd(bomb, limit); !errors.Is(err, ErrDecompressedTooLarge) {
		t.Fatalf("DecompressZstd 炸弹 = %v，期望 ErrDecompressedTooLarge", err)
	}

	// 空输入流必须被识别为无效 zstd 流
	emptyR, err := NewBoundedZstdReader(bytes.NewReader(nil), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer emptyR.Close()
	if _, err := io.ReadAll(emptyR); !errors.Is(err, ErrInvalidZstdStream) {
		t.Fatalf("空流解压 = %v，期望 ErrInvalidZstdStream", err)
	}

	// 合法的 0 字节 zstd 帧在上限 0 时正常返回 EOF
	zeroFrame, err := CompressZstd(nil)
	if err != nil {
		t.Fatal(err)
	}
	zeroR, err := NewBoundedZstdReader(bytes.NewReader(zeroFrame), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer zeroR.Close()
	gotZero, err := io.ReadAll(zeroR)
	if err != nil || len(gotZero) != 0 {
		t.Fatalf("合法 0 字节 zstd 帧 = (%d, %v)，期望 (0, nil)", len(gotZero), err)
	}
}
