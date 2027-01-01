package cas

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseUploadSize(t *testing.T) {
	t.Parallel()
	validTok := strings.Repeat("a", uploadTokenLen)
	tests := []struct {
		name     string
		uploadID string
		wantSize int64
		wantOK   bool
	}{
		{name: "零字节", uploadID: "0_" + validTok, wantSize: 0, wantOK: true},
		{name: "普通大小", uploadID: "293601280_" + validTok, wantSize: 293601280, wantOK: true},
		{name: "最大大小", uploadID: strconv.FormatInt(MaxObjectSize, 10) + "_" + validTok, wantSize: MaxObjectSize, wantOK: true},
		{name: "含连字符和下划线", uploadID: "128_aB0-_" + strings.Repeat("z", uploadTokenLen-5), wantSize: 128, wantOK: true},
		{name: "超过最大大小", uploadID: strconv.FormatInt(MaxObjectSize+1, 10) + "_" + validTok, wantOK: false},
		{name: "负数", uploadID: "-1_" + validTok, wantOK: false},
		{name: "前导零", uploadID: "01_" + validTok, wantOK: false},
		{name: "前导加号", uploadID: "+5_" + validTok, wantOK: false},
		{name: "缺少分隔符", uploadID: "100" + validTok, wantOK: false},
		{name: "token 长度不符", uploadID: "100_short", wantOK: false},
		{name: "token 含路径字符", uploadID: "100_../" + strings.Repeat("a", uploadTokenLen-3), wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ParseUploadSize(tt.uploadID)
			if ok != tt.wantOK || (ok && got != tt.wantSize) {
				t.Fatalf("ParseUploadSize(%q) = (%d, %v)，期望 (%d, %v)", tt.uploadID, got, ok, tt.wantSize, tt.wantOK)
			}
		})
	}
}

func TestFSStoreChunkedUploadRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := &FSStore{Root: t.TempDir()}
	payload := bytes.Repeat([]byte("kiln-cas-chunk-0123456789abcdef"), 4096)
	digest := Digest(payload)
	total := int64(len(payload))

	uploadID, err := s.CreateUpload(ctx, digest, total)
	if err != nil {
		t.Fatalf("CreateUpload：%v", err)
	}
	off, size, err := s.UploadOffset(ctx, digest, uploadID)
	if err != nil || off != 0 || size != total {
		t.Fatalf("初始 UploadOffset = (%d, %d, %v)，期望 (0, %d, nil)", off, size, err, total)
	}

	// 按不等长分片依次追加：最后一个分片之前对象对 Has/Get 不可见
	splits := []int64{40_000, 95_000, total}
	var prev int64
	for i, end := range splits {
		chunk := payload[prev:end]
		newOff, complete, err := s.AppendUpload(ctx, digest, uploadID, prev, int64(len(chunk)), bytes.NewReader(chunk))
		if err != nil {
			t.Fatalf("第 %d 片 AppendUpload：%v", i+1, err)
		}
		wantComplete := end == total
		if newOff != end || complete != wantComplete {
			t.Fatalf("第 %d 片结果 = (%d, %v)，期望 (%d, %v)", i+1, newOff, complete, end, wantComplete)
		}
		has, err := s.Has(ctx, digest)
		if err != nil || has != wantComplete {
			t.Fatalf("第 %d 片后 Has = (%v, %v)，期望 %v", i+1, has, err, wantComplete)
		}
		prev = end
	}

	// 完成后临时会话已原子重命名为最终对象，无残留文件
	if _, _, err := s.UploadOffset(ctx, digest, uploadID); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("完成后 UploadOffset = %v，期望 ErrUploadNotFound", err)
	}
	assertNoTempFiles(t, s, digest)

	gotSize, err := s.Size(ctx, digest)
	if err != nil || gotSize != total {
		t.Fatalf("Size = (%d, %v)，期望 %d", gotSize, err, total)
	}
	rc, rsize, err := s.Get(ctx, digest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || rsize != total || !bytes.Equal(got, payload) {
		t.Fatalf("读取完成对象大小 = %d/%d，err = %v，内容一致 = %v", len(got), rsize, err, bytes.Equal(got, payload))
	}
}

func TestFSStoreChunkedUploadZeroBytes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := &FSStore{Root: t.TempDir()}
	emptyDigest := Digest(nil)

	id, err := s.CreateUpload(ctx, emptyDigest, 0)
	if err != nil {
		t.Fatal(err)
	}
	off, complete, err := s.AppendUpload(ctx, emptyDigest, id, 0, 0, bytes.NewReader(nil))
	if err != nil || !complete || off != 0 {
		t.Fatalf("空对象完成 = (%d, %v, %v)", off, complete, err)
	}
	if sz, err := s.Size(ctx, emptyDigest); err != nil || sz != 0 {
		t.Fatalf("空对象 Size = (%d, %v)", sz, err)
	}
	assertNoTempFiles(t, s, emptyDigest)
}

func TestFSStoreChunkedUploadResumeAfterReadFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := &FSStore{Root: t.TempDir()}
	data := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	digest := Digest(data)
	total := int64(len(data))

	id, err := s.CreateUpload(ctx, digest, total)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AppendUpload(ctx, digest, id, 0, 10, bytes.NewReader(data[:10])); err != nil {
		t.Fatal(err)
	}
	// 第二片声明 16 字节，读到 6 字节后断流：已写入的 16 字节保留在临时文件中供断点续传
	persisted, complete, err := s.AppendUpload(ctx, digest, id, 10, 16, failingReader(string(data[10:16])))
	if !errors.Is(err, errRead) || complete || persisted != 16 {
		t.Fatalf("中途读取失败 = (%d, %v, %v)，期望 (16, false, errRead)", persisted, complete, err)
	}
	off, _, err := s.UploadOffset(ctx, digest, id)
	if err != nil || off != 16 {
		t.Fatalf("断点查询 UploadOffset = (%d, %v)，期望 16", off, err)
	}
	// 从落盘偏移量 16 补传剩余字节并完成校验
	rest := data[16:]
	finalOff, complete, err := s.AppendUpload(ctx, digest, id, 16, int64(len(rest)), bytes.NewReader(rest))
	if err != nil || !complete || finalOff != total {
		t.Fatalf("续传完成 = (%d, %v, %v)", finalOff, complete, err)
	}
	assertNoTempFiles(t, s, digest)
}

func TestFSStoreChunkedUploadDuplicatePreservesSession(t *testing.T) {
	t.Parallel()
	data := []byte("0123456789abcdefghij")
	digest := Digest(data)
	total := int64(len(data))

	for _, tc := range []struct {
		name   string
		offset int64
		body   []byte
	}{
		{name: "重复首片偏移", offset: 0, body: data[:10]},
		{name: "重叠滞后偏移", offset: 5, body: data[5:10]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s := &FSStore{Root: t.TempDir()}
			id, err := s.CreateUpload(ctx, digest, total)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.AppendUpload(ctx, digest, id, 0, 10, bytes.NewReader(data[:10])); err != nil {
				t.Fatal(err)
			}
			gotOff, complete, err := s.AppendUpload(ctx, digest, id, tc.offset, int64(len(tc.body)), bytes.NewReader(tc.body))
			oe, ok := errors.AsType[*UploadOffsetError](err)
			if !ok || complete || gotOff != 10 || oe.Current != 10 || oe.Got != tc.offset {
				t.Fatalf("重复分片结果 = (%d, %v, %v)，期望 UploadOffsetError{Current:10, Got:%d}", gotOff, complete, err, tc.offset)
			}
			off, _, err := s.UploadOffset(ctx, digest, id)
			if err != nil || off != 10 {
				t.Fatalf("重复分片后会话应保留在 10：off=%d err=%v", off, err)
			}
			finalOff, complete, err := s.AppendUpload(ctx, digest, id, 10, total-10, bytes.NewReader(data[10:]))
			if err != nil || !complete || finalOff != total {
				t.Fatalf("从保留会话续传应成功：(%d, %v, %v)", finalOff, complete, err)
			}
			assertNoTempFiles(t, s, digest)
		})
	}
}

func TestFSStoreChunkedUploadRejectionsCleanTemp(t *testing.T) {
	t.Parallel()
	data := []byte("0123456789abcdefghij")
	digest := Digest(data)
	total := int64(len(data))

	tests := []struct {
		name        string
		firstChunk  []byte
		offset      int64
		declaredLen int64
		body        []byte
		matchErr    func(err error) bool
	}{
		{
			name:        "乱序跳跃分片拒绝",
			firstChunk:  data[:8],
			offset:      12,
			declaredLen: 4,
			body:        data[12:16],
			matchErr: func(err error) bool {
				oe, ok := errors.AsType[*UploadOffsetError](err)
				return ok && oe.Current == 8 && oe.Got == 12
			},
		},
		{
			name:        "负数偏移越界",
			firstChunk:  data[:5],
			offset:      -1,
			declaredLen: 5,
			body:        data[:5],
			matchErr:    func(err error) bool { return errors.Is(err, ErrUploadOutOfBounds) },
		},
		{
			name:        "偏移超过声明总长",
			firstChunk:  data[:5],
			offset:      total + 1,
			declaredLen: 1,
			body:        []byte("x"),
			matchErr:    func(err error) bool { return errors.Is(err, ErrUploadOutOfBounds) },
		},
		{
			name:        "声明分片长度越界",
			firstChunk:  data[:15],
			offset:      15,
			declaredLen: 6,
			body:        []byte("123456"),
			matchErr:    func(err error) bool { return errors.Is(err, ErrUploadOutOfBounds) },
		},
		{
			name:        "极大声明长度防溢出越界",
			firstChunk:  data[:15],
			offset:      15,
			declaredLen: math.MaxInt64,
			body:        []byte("x"),
			matchErr:    func(err error) bool { return errors.Is(err, ErrUploadOutOfBounds) },
		},
		{
			name:        "未知长度流式体积越界",
			firstChunk:  data[:15],
			offset:      15,
			declaredLen: -1,
			body:        []byte("123456"),
			matchErr:    func(err error) bool { return errors.Is(err, ErrUploadOutOfBounds) },
		},
		{
			name:        "完整字节与声明 digest 不符",
			firstChunk:  data[:10],
			offset:      10,
			declaredLen: 10,
			body:        []byte("WRONG_TAIL"),
			matchErr: func(err error) bool {
				_, ok := errors.AsType[*DigestMismatchError](err)
				return ok
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s := &FSStore{Root: t.TempDir()}
			id, err := s.CreateUpload(ctx, digest, total)
			if err != nil {
				t.Fatal(err)
			}
			if len(tt.firstChunk) > 0 {
				if _, _, err := s.AppendUpload(ctx, digest, id, 0, int64(len(tt.firstChunk)), bytes.NewReader(tt.firstChunk)); err != nil {
					t.Fatal(err)
				}
			}
			_, complete, err := s.AppendUpload(ctx, digest, id, tt.offset, tt.declaredLen, bytes.NewReader(tt.body))
			if err == nil || complete || !tt.matchErr(err) {
				t.Fatalf("分片校验结果不符合预期：complete=%v, err=%v", complete, err)
			}
			if has, err := s.Has(ctx, digest); err != nil || has {
				t.Fatalf("拒绝后不应生成对象：has=%v, err=%v", has, err)
			}
			assertNoTempFiles(t, s, digest)
		})
	}
}

func TestFSStoreChunkedUploadIsolationAndWalk(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := &FSStore{Root: t.TempDir()}
	// 构造两个同目录前缀或不同 digest 的对象：uploadID 绑定在创建时的 digest 上，不能跨 digest 混用
	a := Digest([]byte("alpha-object"))
	b := Digest([]byte("bravo-object"))

	id, err := s.CreateUpload(ctx, a, 12)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AppendUpload(ctx, a, id, 0, 5, strings.NewReader("alpha")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UploadOffset(ctx, b, id); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("跨 digest 查询应返回 ErrUploadNotFound，实际 %v", err)
	}
	if _, _, err := s.AppendUpload(ctx, b, id, 0, 5, strings.NewReader("bravo")); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("跨 digest 追加应返回 ErrUploadNotFound，实际 %v", err)
	}

	// 受控 Reader 先写入前 2 字节（"-o"，磁盘达到 7 字节）后阻塞第 2 次读取，在此期间并发发起 UploadOffset：
	// 会话互斥锁必须阻塞 UploadOffset 直至整片 3 字节（"-ob"，最终 8 字节）写入完成，绝不能暴露中间偏移 7。
	firstWrite := make(chan struct{})
	releaseTail := make(chan struct{})
	reader := &pausedTailReader{
		head:    []byte("-o"),
		tail:    []byte("b"),
		onPause: func() { close(firstWrite) },
		release: releaseTail,
	}
	type appendRes struct {
		off      int64
		complete bool
		err      error
	}
	appendCh := make(chan appendRes, 1)
	go func() {
		off, complete, err := s.AppendUpload(ctx, a, id, 5, 3, reader)
		appendCh <- appendRes{off: off, complete: complete, err: err}
	}()
	<-firstWrite

	type queryRes struct {
		off   int64
		total int64
		err   error
	}
	queryCh := make(chan queryRes, 1)
	go func() {
		off, total, err := s.UploadOffset(ctx, a, id)
		queryCh <- queryRes{off: off, total: total, err: err}
	}()

	select {
	case q := <-queryCh:
		close(releaseTail)
		t.Fatalf("UploadOffset 在 AppendUpload 持锁写入中途提前返回：off=%d, err=%v", q.off, q.err)
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseTail)

	ar := <-appendCh
	if ar.err != nil || ar.complete || ar.off != 8 {
		t.Fatalf("AppendUpload 结果 = (%d, %v, %v)，期望 (8, false, nil)", ar.off, ar.complete, ar.err)
	}
	qr := <-queryCh
	if qr.err != nil || qr.off != 8 || qr.total != 12 {
		t.Fatalf("UploadOffset 结果 = (%d, %d, %v)，期望 (8, 12, nil)", qr.off, qr.total, qr.err)
	}

	// 未完成的分片临时文件可被 Walk 枚举为临时对象（Digest 为空），供服务端 GC 回收
	var tempCount int
	var tempSize int64
	if err := s.Walk(ctx, func(o Object) error {
		if o.Digest == "" {
			tempCount++
			tempSize = o.Size
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if tempCount != 1 || tempSize != 8 {
		t.Fatalf("Walk 枚举临时文件 = (%d 个, %d 字节)，期望 (1 个, 8 字节)", tempCount, tempSize)
	}

	if err := s.AbortUpload(ctx, a, id); err != nil {
		t.Fatal(err)
	}
	assertNoTempFiles(t, s, a)
}

func TestFSStoreChunkedUploadCanceledWaiterPreservesSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := &FSStore{Root: t.TempDir()}
	payload := []byte("01234567")
	digest := Digest(payload)

	id, err := s.CreateUpload(ctx, digest, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}

	// 首条 PATCH 持锁写入前 2 字节后暂停；第二条同偏移 PATCH 排队等锁并在首条完成前取消上下文
	firstPaused := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstReader := &pausedTailReader{
		head:    payload[:2],
		tail:    payload[2:4],
		onPause: func() { close(firstPaused) },
		release: releaseFirst,
	}
	type appendRes struct {
		off      int64
		complete bool
		err      error
	}
	firstCh := make(chan appendRes, 1)
	go func() {
		off, complete, err := s.AppendUpload(ctx, digest, id, 0, 4, firstReader)
		firstCh <- appendRes{off: off, complete: complete, err: err}
	}()
	<-firstPaused

	waitCtx, cancelWait := context.WithCancel(ctx)
	secondCh := make(chan appendRes, 1)
	go func() {
		off, complete, err := s.AppendUpload(waitCtx, digest, id, 0, 4, bytes.NewReader(payload[:4]))
		secondCh <- appendRes{off: off, complete: complete, err: err}
	}()
	// 给第二条协程进入锁等待的时间后取消其上下文：应当在首条释放锁前立即以 context.Canceled 退出
	time.Sleep(15 * time.Millisecond)
	cancelWait()

	select {
	case r2 := <-secondCh:
		if !errors.Is(r2.err, context.Canceled) {
			close(releaseFirst)
			t.Fatalf("排队中取消的 AppendUpload err = %v，期望 context.Canceled", r2.err)
		}
	case <-time.After(time.Second):
		close(releaseFirst)
		t.Fatal("排队中的 AppendUpload 在 context 取消后未及时退出")
	}

	close(releaseFirst)
	r1 := <-firstCh
	if r1.err != nil || r1.complete || r1.off != 4 {
		t.Fatalf("首条 AppendUpload = (%d, %v, %v)，期望 (4, false, nil)", r1.off, r1.complete, r1.err)
	}

	// 锁空闲时若已取消的请求到达（select 可能命中获锁分支），临界区内复查 ctx.Err() 也绝不能误判 offset!=cur 并删除有效会话
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	for range 32 {
		if _, _, err := s.AppendUpload(canceledCtx, digest, id, 0, 4, bytes.NewReader(payload[:4])); !errors.Is(err, context.Canceled) {
			t.Fatalf("锁空闲时已取消的 AppendUpload err = %v，期望 context.Canceled", err)
		}
	}

	off, total, err := s.UploadOffset(ctx, digest, id)
	if err != nil || off != 4 || total != 8 {
		t.Fatalf("取消排队请求后 UploadOffset = (%d, %d, %v)，期望保留 (4, 8, nil)", off, total, err)
	}

	// 继续补传后 4 字节应正常完成校验与落盘
	finalOff, complete, err := s.AppendUpload(ctx, digest, id, 4, 4, bytes.NewReader(payload[4:]))
	if err != nil || !complete || finalOff != 8 {
		t.Fatalf("续传剩余分片 = (%d, %v, %v)，期望 (8, true, nil)", finalOff, complete, err)
	}
	assertNoLeakedUploadLocks(t, s)
}

func TestFSStoreChunkedUploadIndependentSessionsNeverBlockEachOther(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := &FSStore{Root: t.TempDir()}

	slowPayload := []byte("slow-session-payload")
	slowDigest := Digest(slowPayload)
	slowID, err := s.CreateUpload(ctx, slowDigest, int64(len(slowPayload)))
	if err != nil {
		t.Fatal(err)
	}

	// 创建 80 个独立上传会话：按会话精确加锁时，慢会话持锁读取期间不得阻塞任何其他独立会话的查询、追加与完成
	const peers = 80
	type peerSession struct {
		payload []byte
		digest  string
		id      string
	}
	sessions := make([]peerSession, peers)
	for i := range peers {
		p := []byte("peer-session-payload-" + strconv.Itoa(i))
		d := Digest(p)
		id, err := s.CreateUpload(ctx, d, int64(len(p)))
		if err != nil {
			t.Fatal(err)
		}
		sessions[i] = peerSession{payload: p, digest: d, id: id}
	}

	slowPaused := make(chan struct{})
	releaseSlow := make(chan struct{})
	slowDone := make(chan error, 1)
	go func() {
		_, _, err := s.AppendUpload(ctx, slowDigest, slowID, 0, int64(len(slowPayload)), &pausedTailReader{
			head:    slowPayload[:4],
			tail:    slowPayload[4:],
			onPause: func() { close(slowPaused) },
			release: releaseSlow,
		})
		slowDone <- err
	}()
	<-slowPaused

	peerCtx, cancelPeers := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancelPeers()
	for i, ps := range sessions {
		off, total, err := s.UploadOffset(peerCtx, ps.digest, ps.id)
		if err != nil || off != 0 || total != int64(len(ps.payload)) {
			close(releaseSlow)
			t.Fatalf("慢会话暂停期间第 %d 个独立会话 UploadOffset 失败 = (%d, %d, %v)", i, off, total, err)
		}
		endOff, complete, err := s.AppendUpload(peerCtx, ps.digest, ps.id, 0, int64(len(ps.payload)), bytes.NewReader(ps.payload))
		if err != nil || !complete || endOff != int64(len(ps.payload)) {
			close(releaseSlow)
			t.Fatalf("慢会话暂停期间第 %d 个独立会话 AppendUpload 失败 = (%d, %v, %v)", i, endOff, complete, err)
		}
	}

	close(releaseSlow)
	if err := <-slowDone; err != nil {
		t.Fatalf("慢会话完成失败：%v", err)
	}
	assertNoLeakedUploadLocks(t, s)
}

func assertNoLeakedUploadLocks(t *testing.T, s *FSStore) {
	t.Helper()
	s.uploadMu.Lock()
	n := len(s.uploadLocks)
	s.uploadMu.Unlock()
	if n != 0 {
		t.Fatalf("FSStore 残留未释放的会话锁条目：%d", n)
	}
}

func assertNoTempFiles(t *testing.T, s *FSStore, digest string) {
	t.Helper()
	p, err := s.Path(digest)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(p))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			t.Fatalf("残留临时上传文件：%s", e.Name())
		}
	}
}

type pausedTailReader struct {
	head    []byte
	tail    []byte
	step    int
	onPause func()
	release <-chan struct{}
}

func (p *pausedTailReader) Read(b []byte) (int, error) {
	switch p.step {
	case 0:
		p.step = 1
		n := copy(b, p.head)
		return n, nil
	case 1:
		p.step = 2
		p.onPause()
		<-p.release
		n := copy(b, p.tail)
		return n, io.EOF
	default:
		return 0, io.EOF
	}
}

func TestFSStoreRemoveStaleUploadConcurrencyAndBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := &FSStore{Root: t.TempDir()}

	// 1. 并发 AppendUpload 持锁刷新 mtime 时，RemoveStaleUpload 必须等锁复查 mtime 且不误删活跃会话。
	payload := []byte("0123456789")
	digest := Digest(payload)
	id, err := s.CreateUpload(ctx, digest, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	uploadPath, _, err := s.uploadPath(digest, id)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(uploadPath, old, old); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-time.Hour)

	paused := make(chan struct{})
	release := make(chan struct{})
	reader := &pausedTailReader{
		head:    payload[:3],
		tail:    payload[3:6],
		onPause: func() { close(paused) },
		release: release,
	}
	appendDone := make(chan error, 1)
	go func() {
		_, _, err := s.AppendUpload(ctx, digest, id, 0, 6, reader)
		appendDone <- err
	}()
	<-paused

	type removeRes struct {
		size    int64
		removed bool
		err     error
	}
	removeCh := make(chan removeRes, 1)
	go func() {
		sz, ok, err := s.RemoveStaleUpload(ctx, uploadPath, cutoff)
		removeCh <- removeRes{size: sz, removed: ok, err: err}
	}()
	select {
	case r := <-removeCh:
		close(release)
		t.Fatalf("RemoveStaleUpload 在 AppendUpload 持锁期间提前返回：%+v", r)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)

	if err := <-appendDone; err != nil {
		t.Fatalf("AppendUpload：%v", err)
	}
	if r := <-removeCh; r.err != nil || r.removed {
		t.Fatalf("刚刷新 mtime 的活跃临时文件不应被删除：%+v", r)
	}
	if off, _, err := s.UploadOffset(ctx, digest, id); err != nil || off != 6 {
		t.Fatalf("活跃临时文件应保留 6 字节：off=%d err=%v", off, err)
	}

	// 2. 真正超期的临时文件被删除并返回字节大小。
	if err := os.Chtimes(uploadPath, old, old); err != nil {
		t.Fatal(err)
	}
	sz, removed, err := s.RemoveStaleUpload(ctx, uploadPath, cutoff)
	if err != nil || !removed || sz != 6 {
		t.Fatalf("超期临时文件清理结果 = (%d, %v, %v)，期望 (6, true, nil)", sz, removed, err)
	}
	if _, _, err := s.UploadOffset(ctx, digest, id); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("删除后会话应不存在：%v", err)
	}

	// 3. 拒绝越界路径或非 .upload-* 路径。
	committedPath, err := s.Path(digest)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		committedPath,
		filepath.Join(s.Root, ".upload-escape"),
		filepath.Join(s.Root, "sha256", ".upload-root"),
		filepath.Join(s.Root, "sha256", "zz", ".upload-badshard"),
		filepath.Join(s.Root, "sha256", "aa", "nested", ".upload-deep"),
	} {
		if _, _, err := s.RemoveStaleUpload(ctx, bad, time.Now()); !errors.Is(err, ErrInvalidUpload) {
			t.Errorf("非法路径 %q 应返回 ErrInvalidUpload，实际 %v", bad, err)
		}
	}
}
