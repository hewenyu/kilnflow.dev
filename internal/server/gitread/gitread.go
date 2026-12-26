// Package gitread 读取仓库在 GitHub 上的 git 对象（tree、blob、commit 时间）并缓存，解析分支、tag 和 commit。CI 的规划和
// AI 审计的规划共用（只是读取机制，不含领域判断）。
package gitread

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/gitref"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// 从 GitHub 读取的对象的缓存容量（条目数）。按 commit 或 blob 寻址，内容不会变化，满了整体清空。
const (
	treeCacheSize       = 256
	blobCacheSize       = 2048
	maxBlobCacheBytes   = 64 << 20
	commitTimeCacheSize = 4096
)

// Reader 读取并缓存 git 对象。可以并发使用。
type Reader struct {
	trees   *boundedCache[*gh.Tree]
	blobs   *boundedCache[[]byte]
	commits *boundedCache[int64]
}

// New 返回 Reader。
func New() *Reader {
	return &Reader{
		trees:   newBoundedCache[*gh.Tree](treeCacheSize, 0, nil),
		blobs:   newBoundedCache(blobCacheSize, maxBlobCacheBytes, func(b []byte) int { return len(b) }),
		commits: newBoundedCache[int64](commitTimeCacheSize, 0, nil),
	}
}

// cacheKey 返回仓库中按 sha 寻址的对象的缓存键。
func cacheKey(repo *store.Repo, sha string) string {
	return fmt.Sprintf("%d:%s", repo.ID, sha)
}

// Tree 返回 commit 的完整 git tree。
func (r *Reader) Tree(ctx context.Context, inst *gh.Inst, repo *store.Repo, sha string) (*gh.Tree, error) {
	return r.trees.getOrLoad(cacheKey(repo, sha), func() (*gh.Tree, error) {
		return inst.GetTree(ctx, repo.FullName(), sha, true)
	})
}

// Blob 返回 blob 的内容。
func (r *Reader) Blob(ctx context.Context, inst *gh.Inst, repo *store.Repo, sha string) ([]byte, error) {
	return r.blobs.getOrLoad(cacheKey(repo, sha), func() ([]byte, error) {
		return inst.GetBlob(ctx, repo.FullName(), sha)
	})
}

// CommitTime 返回 commit 的提交时间（Unix 秒）。
func (r *Reader) CommitTime(ctx context.Context, inst *gh.Inst, repo *store.Repo, sha string) (int64, error) {
	return r.commits.getOrLoad(cacheKey(repo, sha), func() (int64, error) {
		c, err := inst.GetCommit(ctx, repo.FullName(), sha)
		if err != nil {
			return 0, err
		}
		return c.Committer.Date.Unix(), nil
	})
}

// FindBlob 返回 tree 中 path 文件的 blob sha，没有时返回空。
func FindBlob(t *gh.Tree, path string) string {
	for _, e := range t.Tree {
		if e.Type == "blob" && e.Path == path {
			return e.SHA
		}
	}
	return ""
}

// RefError 表示 ref 找不到（调用方据此返回参数错误）。
type RefError struct{ Err error }

func (e *RefError) Error() string { return e.Err.Error() }
func (e *RefError) Unwrap() error { return e.Err }

// IsRefError 判断 err 是否为 *RefError。
func IsRefError(err error) bool {
	var re *RefError
	return errors.As(err, &re)
}

// ResolveRef 解析分支、tag 或不带前缀的 ref（先当作分支，再当作 tag），返回完整的 ref 和 commit。ref 为空时为默认分支。
// 找不到时返回 *RefError。
func ResolveRef(ctx context.Context, inst *gh.Inst, repo *store.Repo, ref string) (fullRef, sha string, err error) {
	if ref == "" {
		ref = gitref.BranchPrefix + repo.DefaultBranch
	}
	branchSHA := func(branch string) (string, error) {
		r, err := inst.GetRef(ctx, repo.FullName(), "heads/"+branch)
		if err != nil {
			return "", err
		}
		return r.Object.SHA, nil
	}
	if tag, ok := strings.CutPrefix(ref, gitref.TagPrefix); ok {
		sha, _, err = inst.ResolveTag(ctx, repo.FullName(), tag)
	} else if branch, ok := strings.CutPrefix(ref, gitref.BranchPrefix); ok {
		sha, err = branchSHA(branch)
	} else {
		sha, fullRef, err = resolveShortRef(ctx, inst, repo, ref, branchSHA)
		if err == nil {
			return fullRef, sha, nil
		}
	}
	if err != nil {
		return "", "", &RefError{Err: fmt.Errorf("找不到 ref %s：%w", ref, err)}
	}
	return ref, sha, nil
}

// resolveShortRef 解析不带前缀的 ref：先当作分支，再当作 tag。都找不到时返回分支的错误。
func resolveShortRef(ctx context.Context, inst *gh.Inst, repo *store.Repo, ref string, branchSHA func(string) (string, error)) (sha, fullRef string, err error) {
	sha, err = branchSHA(ref)
	if err == nil {
		return sha, gitref.BranchPrefix + ref, nil
	}
	if tagSHA, _, terr := inst.ResolveTag(ctx, repo.FullName(), ref); terr == nil {
		return tagSHA, gitref.TagPrefix + ref, nil
	}
	return "", "", err
}

type cacheEntry[V any] struct {
	val  V
	size int
}

type inflightCall[V any] struct {
	done chan struct{}
	val  V
	err  error
}

type boundedCache[V any] struct {
	mu       sync.Mutex
	limit    int
	maxBytes int
	sizeFn   func(V) int
	bytes    int
	order    []string
	m        map[string]cacheEntry[V]
	inflight map[string]*inflightCall[V]
}

func newBoundedCache[V any](limit, maxBytes int, sizeFn func(V) int) *boundedCache[V] {
	return &boundedCache[V]{
		limit:    limit,
		maxBytes: maxBytes,
		sizeFn:   sizeFn,
		m:        map[string]cacheEntry[V]{},
		inflight: map[string]*inflightCall[V]{},
	}
}

func (c *boundedCache[V]) Get(k string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	return e.val, ok
}

func (c *boundedCache[V]) Put(k string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(k, v)
}

func (c *boundedCache[V]) putLocked(k string, v V) {
	sz := 0
	if c.sizeFn != nil {
		sz = max(0, c.sizeFn(v))
	}
	if c.maxBytes > 0 && sz > c.maxBytes {
		return
	}
	if old, exists := c.m[k]; exists {
		c.bytes -= old.size
		c.m[k] = cacheEntry[V]{val: v, size: sz}
		c.bytes += sz
		c.evictLocked()
		return
	}
	c.m[k] = cacheEntry[V]{val: v, size: sz}
	c.order = append(c.order, k)
	c.bytes += sz
	c.evictLocked()
}

func (c *boundedCache[V]) evictLocked() {
	for len(c.order) > 0 && (len(c.m) > c.limit || (c.maxBytes > 0 && c.bytes > c.maxBytes)) {
		oldest := c.order[0]
		c.order[0] = ""
		c.order = c.order[1:]
		if e, ok := c.m[oldest]; ok {
			c.bytes -= e.size
			delete(c.m, oldest)
		}
	}
	if len(c.order) == 0 {
		c.order = nil
	} else if cap(c.order) > 2*c.limit && len(c.order) < cap(c.order)/4 {
		c.order = append([]string(nil), c.order...)
	}
}

func (c *boundedCache[V]) getOrLoad(k string, load func() (V, error)) (V, error) {
	c.mu.Lock()
	if e, ok := c.m[k]; ok {
		c.mu.Unlock()
		return e.val, nil
	}
	if call, ok := c.inflight[k]; ok {
		c.mu.Unlock()
		<-call.done
		return call.val, call.err
	}
	call := &inflightCall[V]{done: make(chan struct{})}
	c.inflight[k] = call
	c.mu.Unlock()

	v, err := load()
	call.val, call.err = v, err

	c.mu.Lock()
	if err == nil {
		c.putLocked(k, v)
	}
	delete(c.inflight, k)
	close(call.done)
	c.mu.Unlock()
	return v, err
}
