package runnerapi

import (
	"bytes"
	"strings"
	"testing"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
)

func TestService_ZstdNegotiationFlags(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	run := h.addRun(h.addRepo())
	h.addJob(run)

	jobs := r.mustAcquire(1, 1)
	if !jobs[0].GetLogCompressionZstd() {
		t.Fatal("Acquire 下发的 JobSpec.LogCompressionZstd 应为 true")
	}

	missing := cas.Digest([]byte("negotiation-blob"))
	up, err := h.client.PrepareUpload(t.Context(), withAuth(r.token, &runnerv1.PrepareUploadRequest{
		Ref:   jobs[0].Ref,
		Blobs: []*runnerv1.BlobRef{{Digest: missing, Size: 16}},
	}))
	if err != nil {
		t.Fatalf("PrepareUpload：%v", err)
	}
	if !up.Msg.GetSupportsZstd() {
		t.Fatal("PrepareUploadResponse.SupportsZstd 应为 true")
	}
}

func TestService_AppendLogZstd(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r := h.enrollRunner()
	_, ref := h.claimOne(r)

	part1 := []byte(strings.Repeat("step-1-output-line-with-repeating-text\n", 64))
	part2 := []byte("plain-raw-chunk\n")
	part3 := []byte(strings.Repeat("step-2-compressed-tail\n", 64))

	comp1, err := cas.CompressZstd(part1)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{
		Ref:         ref,
		Offset:      0,
		Data:        comp1,
		Compression: cas.EncodingZstd,
	}))
	if err != nil {
		t.Fatalf("zstd AppendLog 第一段：%v", err)
	}
	if resp.Msg.Committed != int64(len(part1)) {
		t.Fatalf("Committed = %d，期望逻辑长度 %d", resp.Msg.Committed, len(part1))
	}

	// 兼容旧版未压缩日志与混发顺序
	resp, err = h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{
		Ref:    ref,
		Offset: int64(len(part1)),
		Data:   part2,
	}))
	if err != nil || resp.Msg.Committed != int64(len(part1)+len(part2)) {
		t.Fatalf("原文 AppendLog 第二段 = (%v, %v)", resp, err)
	}

	// 重叠偏移的 zstd 重传必须按逻辑字节幂等去重
	overlapRaw := append(append([]byte(nil), part2...), part3...)
	compOverlap, err := cas.CompressZstd(overlapRaw)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{
		Ref:         ref,
		Offset:      int64(len(part1)),
		Data:        compOverlap,
		Compression: cas.EncodingZstd,
	}))
	wantTotal := int64(len(part1) + len(part2) + len(part3))
	if err != nil || resp.Msg.Committed != wantTotal {
		t.Fatalf("重叠 zstd AppendLog = (%v, %v)，期望 committed=%d", resp, err, wantTotal)
	}

	got, _, err := h.svc.logs.Read(ref.AttemptId, 0, wantTotal+64)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append(append([]byte(nil), part1...), part2...), part3...)
	if !bytes.Equal(got, want) {
		t.Fatalf("落盘日志内容不一致：got=%d 字节，want=%d 字节", len(got), len(want))
	}

	// 未知压缩算法、损坏 zstd 流、空 zstd 载荷、超限压缩炸弹均返回 InvalidArgument
	bomb, err := cas.CompressZstd(make([]byte, maxLogDecompressBytes+1))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		compression string
		data        []byte
	}{
		{name: "未知压缩算法", compression: "gzip", data: []byte("raw")},
		{name: "损坏 zstd 流", compression: cas.EncodingZstd, data: []byte("corrupted-zstd")},
		{name: "空 zstd 载荷", compression: cas.EncodingZstd, data: nil},
		{name: "超限日志压缩炸弹", compression: cas.EncodingZstd, data: bomb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{
				Ref:         ref,
				Offset:      wantTotal,
				Data:        tc.data,
				Compression: tc.compression,
			}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("%s 应返回 InvalidArgument，实际：%v", tc.name, err)
			}
		})
	}

	// 拒收后日志长度不得被污染
	if sz, err := h.svc.logs.Size(ref.AttemptId); err != nil || sz != wantTotal {
		t.Fatalf("异常请求后日志长度 = (%d, %v)，期望 %d", sz, err, wantTotal)
	}

	// 过期 epoch 带 zstd 载荷仍返回 STALE_EPOCH
	stale := &runnerv1.AttemptRef{AttemptId: ref.AttemptId, Epoch: ref.Epoch + 1}
	if _, err := h.client.AppendLog(t.Context(), withAuth(r.token, &runnerv1.AppendLogRequest{
		Ref:         stale,
		Offset:      0,
		Data:        comp1,
		Compression: cas.EncodingZstd,
	})); !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("过期 epoch 应返回 STALE_EPOCH：%v", err)
	}
}
