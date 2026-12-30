package cas

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	EncodingZstd     = "zstd"
	EncodingIdentity = "identity"
	// MinZstdBytes 是 CAS 上传/下载启用 zstd 压缩的未压缩最小字节阈值。
	MinZstdBytes = 4 << 10
	// zstdMaxWindowSize 限制解压器最大窗口内存，防止恶意 zstd 帧声明超大窗口耗尽内存。
	zstdMaxWindowSize uint64 = 8 << 20
)

var (
	ErrDecompressedTooLarge = errors.New("cas: 解压后内容超过大小上限")
	ErrInvalidZstdStream    = errors.New("cas: 无效的 zstd 压缩流")
	errCompressedNotSmaller = errors.New("cas: 压缩后未变小")
)

// ParseContentEncoding 解析 HTTP Content-Encoding 请求/响应头。
// 空头或 identity 返回 (false, true)；单一 zstd 返回 (true, true)；其他或多重编码返回 (false, false)。
func ParseContentEncoding(values []string) (useZstd, ok bool) {
	var enc string
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			token := strings.TrimSpace(part)
			if token == "" {
				continue
			}
			if enc != "" {
				return false, false
			}
			enc = token
		}
	}
	switch {
	case enc == "" || strings.EqualFold(enc, EncodingIdentity):
		return false, true
	case strings.EqualFold(enc, EncodingZstd):
		return true, true
	default:
		return false, false
	}
}

// AcceptsZstd 判断 HTTP Accept-Encoding 头是否接受 zstd（排除显式 q=0）。
func AcceptsZstd(values []string) bool {
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			name, params, hasParams := strings.Cut(part, ";")
			if !strings.EqualFold(strings.TrimSpace(name), EncodingZstd) {
				continue
			}
			if !hasParams || qualityPositive(params) {
				return true
			}
		}
	}
	return false
}

func qualityPositive(params string) bool {
	for p := range strings.SplitSeq(params, ";") {
		k, v, ok := strings.Cut(p, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err == nil && q > 0
	}
	return true
}

// CompressZstd 用单协程 zstd 编码器压缩内存切片。
func CompressZstd(src []byte) ([]byte, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	return enc.EncodeAll(src, make([]byte, 0, len(src)/2)), nil
}

type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int64
	exceeded bool
}

func (w *cappedBuffer) Write(p []byte) (int, error) {
	if int64(w.buf.Len())+int64(len(p)) > w.limit {
		w.exceeded = true
		return 0, errCompressedNotSmaller
	}
	return w.buf.Write(p)
}

// CompressZstdIfSmaller 流式尝试将 r 压缩为 zstd；仅当 rawLen >= MinZstdBytes 且压缩后严格小于 rawLen 时返回结果。
func CompressZstdIfSmaller(r io.Reader, rawLen int64) ([]byte, bool, error) {
	if rawLen < MinZstdBytes {
		return nil, false, nil
	}
	cw := &cappedBuffer{limit: rawLen - 1}
	enc, err := zstd.NewWriter(cw, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, false, err
	}
	_, copyErr := io.Copy(enc, r)
	closeErr := enc.Close()
	if cw.exceeded {
		return nil, false, nil
	}
	if copyErr != nil {
		return nil, false, copyErr
	}
	if closeErr != nil {
		return nil, false, closeErr
	}
	if int64(cw.buf.Len()) >= rawLen {
		return nil, false, nil
	}
	return cw.buf.Bytes(), true, nil
}

// NewZstdWriter 创建单协程流式 zstd 编码器；调用方必须 Close 刷新帧尾。
func NewZstdWriter(w io.Writer) (io.WriteCloser, error) {
	return zstd.NewWriter(w, zstd.WithEncoderConcurrency(1))
}

type inputTracker struct {
	r    io.Reader
	seen bool
}

func (t *inputTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.seen = true
	}
	return n, err
}

type boundedZstdReader struct {
	dec       *zstd.Decoder
	tracker   *inputTracker
	remaining int64
	exceeded  bool
}

// NewBoundedZstdReader 创建有界流式 zstd 解压器：解压输出超过 maxBytes 时立即返回 ErrDecompressedTooLarge。
func NewBoundedZstdReader(r io.Reader, maxBytes int64) (io.ReadCloser, error) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	tr := &inputTracker{r: r}
	dec, err := zstd.NewReader(
		tr,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(zstdMaxWindowSize),
		zstd.WithDecoderMaxMemory(zstdMaxWindowSize),
	)
	if err != nil {
		return nil, err
	}
	return &boundedZstdReader{dec: dec, tracker: tr, remaining: maxBytes}, nil
}

func (b *boundedZstdReader) Read(p []byte) (int, error) {
	if b.exceeded {
		return 0, ErrDecompressedTooLarge
	}
	if b.remaining == 0 {
		if len(p) == 0 {
			return 0, nil
		}
		var probe [1]byte
		n, err := b.dec.Read(probe[:])
		if n > 0 {
			b.exceeded = true
			return 0, ErrDecompressedTooLarge
		}
		if errors.Is(err, io.EOF) {
			if !b.tracker.seen {
				return 0, ErrInvalidZstdStream
			}
			return 0, io.EOF
		}
		return 0, fmt.Errorf("%w：%w", ErrInvalidZstdStream, err)
	}
	buf := p
	if int64(len(buf)) > b.remaining {
		buf = buf[:b.remaining]
	}
	n, err := b.dec.Read(buf)
	b.remaining -= int64(n)
	if err == nil {
		return n, nil
	}
	if errors.Is(err, io.EOF) {
		if !b.tracker.seen {
			return n, ErrInvalidZstdStream
		}
		return n, io.EOF
	}
	return n, fmt.Errorf("%w：%w", ErrInvalidZstdStream, err)
}

func (b *boundedZstdReader) Close() error {
	b.dec.Close()
	return nil
}

// DecompressZstd 有界解压内存中的 zstd 字节切片，超过 maxBytes 返回 ErrDecompressedTooLarge。
func DecompressZstd(src []byte, maxBytes int64) ([]byte, error) {
	if len(src) == 0 {
		return nil, ErrInvalidZstdStream
	}
	zr, err := NewBoundedZstdReader(bytes.NewReader(src), maxBytes)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}
