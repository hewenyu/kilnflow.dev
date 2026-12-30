package mergequeue

import "testing"

// OwnsMerge（PLAN #29.4）：事件接入据此判断一次合并是不是由合并队列负责——正在合并的 PR 由队列负责；已经
// 合并的只有合并 commit 与记录一致、并且记录不是自动出队的才由队列负责；排队但不在合并、或者合并 commit 不同都不算。

func TestOwnsMerge(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const head = "1111111111111111111111111111111111111111"
	for i, tt := range []struct {
		name                   string
		state, action          string
		actionHead, actionBase string
		mergeSHA, reason       string
		headSHA, baseRef       string
		want                   bool
	}{
		{"正在合并（兼容旧行空 action_head/action_base）", "queued", "merging", "", "", "", "", head, "main", true},
		{"正在合并（head/base 匹配）", "queued", "merging", head, "main", "", "", head, "main", true},
		{"正在合并（base 不匹配）", "queued", "merging", head, "main", "", "", head, "dev", false},
		{"正在合并（head 不匹配）", "queued", "merging", head, "main", "", "", "2222222222222222222222222222222222222222", "main", false},
		{"已经合并", "merged", "none", "", "", sha, "", head, "main", true},
		{"合并后自动出队", "merged", "none", "", "", sha, "验证超时，自动出队", head, "main", false},
		{"别的 commit", "merged", "none", "", "", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "", head, "main", false},
		{"排队但没在合并", "queued", "none", "", "", "", "", head, "main", false},
	} {
		pr := i + 1
		h.exec(`INSERT INTO merge_queue (repo_id, pr_number, state, action, action_head, action_base, merge_sha, reason) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			repoID, pr, tt.state, tt.action, tt.actionHead, tt.actionBase, tt.mergeSHA, tt.reason)
		got, err := OwnsMerge(h.ctx, h.db, repoID, pr, sha, tt.headSHA, tt.baseRef)
		if err != nil {
			t.Fatalf("%s：%v", tt.name, err)
		}
		if got != tt.want {
			t.Errorf("%s：OwnsMerge = %v，想要 %v", tt.name, got, tt.want)
		}
	}
	// 别的仓库的记录不算
	h.exec(`INSERT INTO merge_queue (repo_id, pr_number, state, action) VALUES ($1,$2,'queued','merging')`, repoID+1, 99)
	if got, err := OwnsMerge(h.ctx, h.db, repoID, 99, sha, head, "main"); err != nil || got {
		t.Fatalf("别的仓库的合并 = %v, %v，想要 false", got, err)
	}
}
