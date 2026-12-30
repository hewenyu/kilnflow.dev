package runnerapi

import (
	"bytes"
	"fmt"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
)

func TestPrepareUploadBatchRefresh(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	r := h.enrollRunner()
	_, ref := h.claimOne(r)

	oldTime := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
	const existingCount = 30
	reqBlobs := make([]*runnerv1.BlobRef, 0, existingCount+4)
	existingDigests := make([]string, 0, existingCount)
	existingSizes := make(map[string]int64, existingCount)

	for i := range existingCount {
		data := []byte(fmt.Sprintf("existing-artifact-blob-%02d", i))
		d := cas.Digest(data)
		if _, err := h.cas.Put(ctx, d, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		// 一半写入 size=0 占位行验证校准，一半写入真实大小验证刷新 last_ref_at。
		initSize := int64(len(data))
		if i%2 == 0 {
			initSize = 0
		}
		h.exec(`INSERT INTO blobs (digest, size, last_ref_at) VALUES ($1, $2, $3)`, d, initSize, oldTime)
		existingDigests = append(existingDigests, d)
		existingSizes[d] = int64(len(data))
		reqBlobs = append(reqBlobs, &runnerv1.BlobRef{Digest: d, Size: int64(len(data))})
	}
	// 重复出现的已存在对象不应重复要求上传。
	reqBlobs = append(reqBlobs, &runnerv1.BlobRef{Digest: existingDigests[0], Size: existingSizes[existingDigests[0]]})

	// 磁盘存在但 blobs 表没有记录的孤立文件：按 PLAN #10.4 必须返回上传目标。
	orphanData := []byte("orphan-cas-file-without-db-row")
	orphanDigest := cas.Digest(orphanData)
	if _, err := h.cas.Put(ctx, orphanDigest, bytes.NewReader(orphanData)); err != nil {
		t.Fatal(err)
	}
	reqBlobs = append(reqBlobs, &runnerv1.BlobRef{Digest: orphanDigest, Size: int64(len(orphanData))})

	// 磁盘不存在的对象：必须返回上传目标。
	missing1 := cas.Digest([]byte("missing-blob-1"))
	missing2 := cas.Digest([]byte("missing-blob-2"))
	reqBlobs = append(reqBlobs,
		&runnerv1.BlobRef{Digest: missing1, Size: 14},
		&runnerv1.BlobRef{Digest: missing2, Size: 14},
	)

	beforeAcquires := h.db.Stat().AcquireCount()
	resp, err := h.client.PrepareUpload(ctx, withAuth(r.token, &runnerv1.PrepareUploadRequest{
		Ref:   ref,
		Blobs: reqBlobs,
	}))
	if err != nil {
		t.Fatalf("PrepareUpload：%v", err)
	}
	// 批量刷新应为单条 UPDATE（鉴权 + attemptJob + 1 次批量 UPDATE 远少于 30 次逐行更新）。
	if acquires := h.db.Stat().AcquireCount() - beforeAcquires; acquires > 8 {
		t.Fatalf("30 个命中对象触发了 %d 次连接借用，未走批量 UPDATE", acquires)
	}

	var gotUploads []string
	for _, u := range resp.Msg.Uploads {
		gotUploads = append(gotUploads, u.Digest)
	}
	wantUploads := []string{orphanDigest, missing1, missing2}
	if !slices.Equal(gotUploads, wantUploads) {
		t.Fatalf("Uploads = %v，期望 %v", gotUploads, wantUploads)
	}

	for _, d := range existingDigests {
		var sz int64
		var refAt time.Time
		if err := h.db.QueryRow(ctx, `SELECT size, last_ref_at FROM blobs WHERE digest=$1`, d).Scan(&sz, &refAt); err != nil {
			t.Fatal(err)
		}
		if sz != existingSizes[d] || !refAt.After(oldTime) {
			t.Errorf("对象 %s：size=%d last_ref_at=%v，期望 size=%d 且时间刷新", d, sz, refAt, existingSizes[d])
		}
	}

	// 同批次中后面对象大小不符时，在执行批量 UPDATE 之前整批拒绝，不提前刷新前面对象的时间。
	h.exec(`UPDATE blobs SET last_ref_at=$2 WHERE digest=$1`, existingDigests[1], oldTime)
	_, err = h.client.PrepareUpload(ctx, withAuth(r.token, &runnerv1.PrepareUploadRequest{
		Ref: ref,
		Blobs: []*runnerv1.BlobRef{
			{Digest: existingDigests[1], Size: existingSizes[existingDigests[1]]},
			{Digest: existingDigests[2], Size: existingSizes[existingDigests[2]] + 999},
		},
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("大小不符应返回 InvalidArgument，实际 %v", err)
	}
	var unchanged time.Time
	if err := h.db.QueryRow(ctx, `SELECT last_ref_at FROM blobs WHERE digest=$1`, existingDigests[1]).Scan(&unchanged); err != nil {
		t.Fatal(err)
	}
	if !unchanged.UTC().Equal(oldTime) {
		t.Fatalf("非法批次不应提前修改 blobs.last_ref_at：got=%v want=%v", unchanged, oldTime)
	}
}

func TestHeartbeatSingleTxRoundtripAndRollbackGuard(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	r := h.enrollRunner()
	jobID, ref := h.claimOne(r)

	oldLease := time.Now().UTC().Add(2 * time.Second).Truncate(time.Microsecond)
	oldSeen := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	h.exec(`UPDATE jobs SET lease_expires_at=$2, started_step=false WHERE id=$1`, jobID, oldLease)
	h.exec(`UPDATE runners SET last_seen_at=$2 WHERE id=$1`, r.id, oldSeen)

	// 1. 不带 Progress 的心跳：单事务更新 jobs 与 runners，不覆盖 attempts.progress。
	before := h.db.Stat().AcquireCount()
	resp, err := h.client.Heartbeat(ctx, withAuth(r.token, &runnerv1.HeartbeatRequest{
		Ref:         ref,
		CurrentStep: -1,
	}))
	if err != nil {
		t.Fatalf("无进度 Heartbeat：%v", err)
	}
	if acquires := h.db.Stat().AcquireCount() - before; acquires > 3 {
		t.Fatalf("Heartbeat 连接借用 %d 次，期望 <= 3（鉴权 + 单事务 CTE）", acquires)
	}
	if resp.Msg.CancelRequested || resp.Msg.LeaseExpiresAt <= oldLease.Unix() {
		t.Fatalf("无进度 Heartbeat 响应异常：%+v", resp.Msg)
	}
	if p := h.progress(ref.AttemptId); p != nil {
		t.Fatalf("无进度 Heartbeat 不应写入 progress：%+v", p)
	}

	// 2. 带 Progress 的心跳：同事务写入 progress、started_step 与 runners.last_seen_at。
	h.exec(`UPDATE runners SET last_seen_at=$2 WHERE id=$1`, r.id, oldSeen)
	before = h.db.Stat().AcquireCount()
	_, err = h.client.Heartbeat(ctx, withAuth(r.token, &runnerv1.HeartbeatRequest{
		Ref:         ref,
		CurrentStep: 1,
		Progress:    &runnerv1.Progress{Phase: runnerv1.Phase_PHASE_STEP, Detail: "compile"},
	}))
	if err != nil {
		t.Fatalf("带进度 Heartbeat：%v", err)
	}
	if acquires := h.db.Stat().AcquireCount() - before; acquires > 3 {
		t.Fatalf("带进度 Heartbeat 连接借用 %d 次，期望 <= 3", acquires)
	}
	if p := h.progress(ref.AttemptId); p == nil || p.Detail != "compile" {
		t.Fatalf("进度未写入：%+v", p)
	}

	// 3. 终态 attempt 遇到晚到带进度心跳：返回 STALE_EPOCH，且不修改 lease_expires_at 或 last_seen_at。
	h.exec(`UPDATE jobs SET lease_expires_at=$2 WHERE id=$1`, jobID, oldLease)
	h.exec(`UPDATE runners SET last_seen_at=$2 WHERE id=$1`, r.id, oldSeen)
	h.exec(`UPDATE attempts SET outcome='succeeded' WHERE id=$1`, ref.AttemptId)
	_, err = h.client.Heartbeat(ctx, withAuth(r.token, &runnerv1.HeartbeatRequest{
		Ref:         ref,
		CurrentStep: 2,
		Progress:    &runnerv1.Progress{Phase: runnerv1.Phase_PHASE_STEP, Detail: "late"},
	}))
	if !rpcerr.IsStaleEpoch(err) {
		t.Fatalf("终态 attempt 心跳应返回 STALE_EPOCH，实际 %v", err)
	}
	var gotLease, gotSeen time.Time
	if err := h.db.QueryRow(ctx, `SELECT j.lease_expires_at, r.last_seen_at FROM jobs j, runners r WHERE j.id=$1 AND r.id=$2`, jobID, r.id).Scan(&gotLease, &gotSeen); err != nil {
		t.Fatal(err)
	}
	if !gotLease.UTC().Equal(oldLease) || !gotSeen.UTC().Equal(oldSeen) {
		t.Fatalf("被拒绝的心跳不应改写 lease 或 last_seen_at：lease=%v seen=%v", gotLease, gotSeen)
	}
}
