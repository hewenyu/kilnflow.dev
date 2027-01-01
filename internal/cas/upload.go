package cas

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
)

const (
	uploadTokenBytes = 16
	uploadTokenLen   = 22
)

type uploadLockEntry struct {
	ch   chan struct{}
	refs int
}

var (
	ErrUploadNotFound    = errors.New("cas: 上传会话不存在")
	ErrInvalidUpload     = errors.New("cas: 上传参数无效")
	ErrUploadOutOfBounds = errors.New("cas: 上传分片超出对象大小范围")
)

// UploadOffsetError 表示收到的分片偏移量与服务端当前已落盘的偏移量不一致（重复或乱序分片）。
type UploadOffsetError struct {
	Current int64
	Got     int64
}

func (e *UploadOffsetError) Error() string {
	return fmt.Sprintf("分片偏移不连续：当前已落盘 %d 字节，收到 offset %d", e.Current, e.Got)
}

// DigestMismatchError 表示上传完成后的完整内容摘要与声明的 digest 不一致。
type DigestMismatchError struct {
	Want string
	Got  string
}

func (e *DigestMismatchError) Error() string {
	return fmt.Sprintf("内容的 digest 为 %s，与声明的 %s 不一致", e.Got, e.Want)
}

// ParseUploadSize 解析并校验服务端签发的 uploadID，返回会话声明的对象总字节数。
func ParseUploadSize(uploadID string) (int64, bool) {
	sizeStr, tok, ok := strings.Cut(uploadID, "_")
	if !ok || len(tok) != uploadTokenLen {
		return 0, false
	}
	for i := range len(tok) {
		c := tok[i]
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !valid {
			return 0, false
		}
	}
	size, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil || size < 0 || size > MaxObjectSize || strconv.FormatInt(size, 10) != sizeStr {
		return 0, false
	}
	return size, true
}

func (s *FSStore) acquireUploadEntry(key string) *uploadLockEntry {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	if s.uploadLocks == nil {
		s.uploadLocks = make(map[string]*uploadLockEntry)
	}
	e := s.uploadLocks[key]
	if e == nil {
		e = &uploadLockEntry{ch: make(chan struct{}, 1)}
		s.uploadLocks[key] = e
	}
	e.refs++
	return e
}

func (s *FSStore) releaseUploadEntry(key string, e *uploadLockEntry) {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	e.refs--
	if e.refs == 0 {
		delete(s.uploadLocks, key)
	}
}

func (s *FSStore) lockUpload(ctx context.Context, key string) (func(), error) {
	e := s.acquireUploadEntry(key)
	select {
	case <-ctx.Done():
		s.releaseUploadEntry(key, e)
		return nil, ctx.Err()
	case e.ch <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-e.ch
			s.releaseUploadEntry(key, e)
			return nil, err
		}
		return func() {
			<-e.ch
			s.releaseUploadEntry(key, e)
		}, nil
	}
}

func (s *FSStore) uploadPath(digest, uploadID string) (string, int64, error) {
	if !ValidDigest(digest) {
		return "", 0, fmt.Errorf("%w：无效的 digest %q", ErrInvalidUpload, digest)
	}
	totalSize, ok := ParseUploadSize(uploadID)
	if !ok {
		return "", 0, fmt.Errorf("%w：无效的上传会话标识", ErrInvalidUpload)
	}
	hx := strings.TrimPrefix(digest, DigestPrefix)
	p := filepath.Join(s.Root, "sha256", hx[:2], tempPrefix+hx+"-"+uploadID)
	return p, totalSize, nil
}

// Size 返回已存在对象的字节数；不存在时返回 ErrNotFound。
func (s *FSStore) Size(_ context.Context, digest string) (int64, error) {
	p, err := s.Path(digest)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// CreateUpload 创建分片上传会话，返回会话标识 uploadID。
func (s *FSStore) CreateUpload(_ context.Context, digest string, totalSize int64) (string, error) {
	if !ValidDigest(digest) {
		return "", fmt.Errorf("%w：无效的 digest %q", ErrInvalidUpload, digest)
	}
	if totalSize < 0 || totalSize > MaxObjectSize {
		return "", fmt.Errorf("%w：无效的对象大小 %d", ErrInvalidUpload, totalSize)
	}
	uploadID := strconv.FormatInt(totalSize, 10) + "_" + randtoken.New(uploadTokenBytes)
	uploadPath, _, err := s.uploadPath(digest, uploadID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(uploadPath), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(uploadPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(uploadPath)
		return "", err
	}
	return uploadID, nil
}

// UploadOffset 返回分片上传会话当前已落盘的字节偏移量和声明的对象总大小。
func (s *FSStore) UploadOffset(ctx context.Context, digest, uploadID string) (offset, totalSize int64, err error) {
	uploadPath, totalSize, err := s.uploadPath(digest, uploadID)
	if err != nil {
		return 0, 0, err
	}
	unlock, err := s.lockUpload(ctx, uploadPath)
	if err != nil {
		return 0, 0, err
	}
	defer unlock()
	st, err := os.Stat(uploadPath)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, totalSize, ErrUploadNotFound
	}
	if err != nil {
		return 0, totalSize, err
	}
	return st.Size(), totalSize, nil
}

// AbortUpload 删除未完成的分片上传临时文件；已不存在时不报错。
func (s *FSStore) AbortUpload(ctx context.Context, digest, uploadID string) error {
	uploadPath, _, err := s.uploadPath(digest, uploadID)
	if err != nil {
		return err
	}
	unlock, err := s.lockUpload(ctx, uploadPath)
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(uploadPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *FSStore) validUploadFilePath(p string) (string, bool) {
	clean := filepath.Clean(p)
	root := filepath.Join(s.Root, "sha256")
	dir := filepath.Dir(clean)
	if filepath.Dir(dir) != root || !isShardDir(filepath.Base(dir)) {
		return "", false
	}
	name := filepath.Base(clean)
	if !strings.HasPrefix(name, tempPrefix) || name == tempPrefix {
		return "", false
	}
	return clean, true
}

// RemoveStaleUpload 在会话锁下复查未提交临时文件的修改时间，仅当仍早于 cutoff 时删除并返回文件大小。
func (s *FSStore) RemoveStaleUpload(ctx context.Context, path string, cutoff time.Time) (int64, bool, error) {
	clean, ok := s.validUploadFilePath(path)
	if !ok {
		return 0, false, fmt.Errorf("%w：非法的上传临时文件路径 %q", ErrInvalidUpload, path)
	}
	unlock, err := s.lockUpload(ctx, clean)
	if err != nil {
		return 0, false, err
	}
	defer unlock()
	st, err := os.Stat(clean)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !st.Mode().IsRegular() || !st.ModTime().Before(cutoff) {
		return 0, false, nil
	}
	if err := os.Remove(clean); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return st.Size(), true, nil
}

// AppendUpload 向上传会话的 offset 处追加分片；全部字节写完后校验完整对象的 sha256 并原子改名到位。
// declaredLen 为请求声明的分片长度，未知时传 -1。
func (s *FSStore) AppendUpload(ctx context.Context, digest, uploadID string, offset, declaredLen int64, r io.Reader) (newOffset int64, complete bool, err error) {
	uploadPath, totalSize, err := s.uploadPath(digest, uploadID)
	if err != nil {
		return 0, false, err
	}
	unlock, err := s.lockUpload(ctx, uploadPath)
	if err != nil {
		return 0, false, err
	}
	defer unlock()

	f, err := os.OpenFile(uploadPath, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, ErrUploadNotFound
	}
	if err != nil {
		return 0, false, err
	}
	abort := func(cause error) (int64, bool, error) {
		_ = f.Close()
		_ = os.Remove(uploadPath)
		return 0, false, cause
	}

	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return 0, false, err
	}
	cur := st.Size()
	if offset < 0 || offset > totalSize {
		return abort(fmt.Errorf("%w：offset %d 超出 [0, %d]", ErrUploadOutOfBounds, offset, totalSize))
	}
	if offset < cur {
		_ = f.Close()
		return cur, false, &UploadOffsetError{Current: cur, Got: offset}
	}
	if offset > cur {
		_ = f.Close()
		_ = os.Remove(uploadPath)
		return cur, false, &UploadOffsetError{Current: cur, Got: offset}
	}
	if declaredLen > totalSize-offset {
		return abort(fmt.Errorf("%w：声明的分片长度 %d 超出剩余大小 %d", ErrUploadOutOfBounds, declaredLen, totalSize-offset))
	}
	if _, err := f.Seek(cur, io.SeekStart); err != nil {
		_ = f.Close()
		return cur, false, err
	}

	written, overflow, writeErr, readErr := appendBounded(f, r, totalSize-cur)
	if overflow {
		return abort(fmt.Errorf("%w：实际写入超出声明的对象大小 %d", ErrUploadOutOfBounds, totalSize))
	}
	if writeErr != nil {
		_ = f.Truncate(cur)
		_ = f.Close()
		return cur, false, writeErr
	}
	if readErr != nil {
		_ = f.Close()
		return cur + written, false, readErr
	}
	if declaredLen >= 0 && written < declaredLen {
		_ = f.Close()
		return cur + written, false, io.ErrUnexpectedEOF
	}

	newOffset = cur + written
	if newOffset < totalSize {
		if err := f.Close(); err != nil {
			return cur, false, err
		}
		return newOffset, false, nil
	}
	return s.finalizeUpload(f, uploadPath, digest, totalSize)
}

func appendBounded(dst io.Writer, src io.Reader, remaining int64) (written int64, overflow bool, writeErr, readErr error) {
	lr := io.LimitReader(src, remaining+1)
	buf := make([]byte, 32<<10)
	for {
		nr, rerr := lr.Read(buf)
		if nr > 0 {
			if written+int64(nr) > remaining {
				return written, true, nil, nil
			}
			nw, werr := dst.Write(buf[:nr])
			if werr != nil || nw != nr {
				if werr == nil {
					werr = io.ErrShortWrite
				}
				return written, false, werr, nil
			}
			written += int64(nw)
		}
		if errors.Is(rerr, io.EOF) {
			return written, false, nil, nil
		}
		if rerr != nil {
			return written, false, nil, rerr
		}
	}
}

func (s *FSStore) finalizeUpload(f *os.File, uploadPath, digest string, totalSize int64) (int64, bool, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return totalSize, false, err
	}
	got, hashed, herr := HashReader(f)
	cerr := f.Close()
	if herr != nil {
		return totalSize, false, herr
	}
	if cerr != nil {
		return totalSize, false, cerr
	}
	if hashed != totalSize || got != digest {
		_ = os.Remove(uploadPath)
		return totalSize, false, &DigestMismatchError{Want: digest, Got: got}
	}
	finalPath, err := s.Path(digest)
	if err != nil {
		return totalSize, false, err
	}
	if err := os.Rename(uploadPath, finalPath); err != nil {
		return totalSize, false, err
	}
	return totalSize, true, nil
}
