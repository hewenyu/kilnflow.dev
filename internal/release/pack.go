// Package release 实现发布 job 中与 Server 状态无关的部分（PLAN #13.4、#13.6）：
// 把上游输出确定性地打包成 asset、生成校验和文件、源仓库名检查和从 CHANGELOG 中取出说明。
package release

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
)

// 打包方式（release.assets[].archive）。
const (
	ArchiveTarGz = "tar.gz" // 默认
	ArchiveZip   = "zip"
	ArchiveNone  = "none" // 不打包，输出必须恰好是一个文件
)

// Asset 是一个准备上传的 Release asset。
type Asset struct {
	Name   string
	Path   string
	Size   int64
	SHA256 string
	// Files 是打包前的原始文件，Names 是包内的路径和符号链接目标（都用于源仓库名检查）。
	Files []string
	Names []string
}

// PackRequest 描述要打包的一个输出。
type PackRequest struct {
	Archive string // ArchiveTarGz（空值同此）、ArchiveZip 或 ArchiveNone
	Name    string // 不含扩展名的 asset 名
	Files   []cas.FileEntry
	// WorkDir 是工作目录：asset 写到它的 assets 子目录，原始文件解压到 _src 子目录。
	WorkDir string
	// ModTime 是包内所有条目的修改时间（保证打包结果确定）。
	ModTime time.Time
}

// Pack 按 archive 方式把一个输出打成 asset 文件。
func Pack(ctx context.Context, store cas.Store, req PackRequest) (*Asset, error) {
	files := slices.Clone(req.Files)
	slices.SortFunc(files, func(a, b cas.FileEntry) int { return cmp.Compare(a.Path, b.Path) })
	if err := ValidateManifestFiles(files); err != nil {
		return nil, err
	}
	fileName, err := assetFileName(req.Archive, req.Name, files)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for _, fe := range files {
		names = append(names, fe.Path)
		if fe.Symlink != "" {
			names = append(names, fe.Symlink)
		}
	}
	srcRoot, err := ensureSubDir(req.WorkDir, "_src")
	if err != nil {
		return nil, err
	}
	srcDir, err := os.MkdirTemp(srcRoot, "asset-")
	if err != nil {
		return nil, err
	}
	assetsDir, err := ensureSubDir(req.WorkDir, "assets")
	if err != nil {
		return nil, err
	}
	p := &packer{store: store, srcDir: srcDir, mtime: req.ModTime}
	dst := filepath.Join(assetsDir, fileName)
	sum, err := p.writeFile(ctx, dst, req.Archive, files)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(dst)
	if err != nil {
		return nil, err
	}
	return &Asset{Name: fileName, Path: dst, Size: st.Size(), SHA256: sum, Files: p.origs, Names: names}, nil
}

func ensureSubDir(parent, name string) (string, error) {
	sub := filepath.Join(parent, name)
	if err := os.Mkdir(sub, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	st, err := os.Stat(sub)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s 不是目录", sub)
	}
	return sub, nil
}

const maxSymlinkHops = 40

// ValidateManifestFiles 校验输出 manifest 的文件列表：路径规范相对且无重名/父子冲突，符号链接不越出输出根且无环，普通文件摘要与大小有效。
func ValidateManifestFiles(files []cas.FileEntry) error {
	seen := make(map[string]bool, len(files))
	symlinks := make(map[string]string)
	for _, fe := range files {
		if err := validateManifestPath(fe.Path); err != nil {
			return err
		}
		if seen[fe.Path] {
			return fmt.Errorf("输出 manifest 中存在重复路径：%q", fe.Path)
		}
		seen[fe.Path] = true
		if fe.Symlink != "" {
			symlinks[fe.Path] = fe.Symlink
			continue
		}
		if fe.Size < 0 {
			return fmt.Errorf("输出文件 %s 大小无效：%d", fe.Path, fe.Size)
		}
		if !cas.ValidDigest(fe.Digest) {
			return fmt.Errorf("输出文件 %s 的 digest 无效：%q", fe.Path, fe.Digest)
		}
	}
	for _, fe := range files {
		for d := path.Dir(fe.Path); d != "." && d != "/"; d = path.Dir(d) {
			if seen[d] {
				return fmt.Errorf("输出 manifest 路径冲突：%q 与父路径 %q 重叠", fe.Path, d)
			}
		}
	}
	for _, fe := range files {
		if fe.Symlink == "" {
			continue
		}
		if err := checkSymlinkWithinRoot(fe.Path, fe.Symlink, symlinks); err != nil {
			return err
		}
	}
	return nil
}

func validateManifestPath(p string) error {
	if p == "" || p == "." || p == ".." ||
		strings.ContainsAny(p, "\\\x00") ||
		strings.HasPrefix(p, "/") ||
		hasDrivePrefix(p) ||
		path.Clean(p) != p ||
		strings.HasPrefix(p, "../") {
		return fmt.Errorf("输出路径 %q 无效：必须是规范的相对路径", p)
	}
	return nil
}

func checkSymlinkWithinRoot(linkPath, target string, symlinks map[string]string) error {
	if target == "" || strings.ContainsAny(target, "\\\x00") || strings.HasPrefix(target, "/") || hasDrivePrefix(target) {
		return fmt.Errorf("符号链接 %s 的目标 %q 无效：必须是相对路径", linkPath, target)
	}
	dir := path.Dir(linkPath)
	var stack []string
	if dir != "." {
		stack = strings.Split(dir, "/")
	}
	queue := strings.Split(target, "/")
	hops := 0
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return fmt.Errorf("符号链接 %s 的目标 %q 指向输出目录之外", linkPath, target)
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, comp)
			cur := strings.Join(stack, "/")
			if next, isLink := symlinks[cur]; isLink {
				hops++
				if hops > maxSymlinkHops {
					return fmt.Errorf("符号链接 %s 的目标 %q 存在循环或层级过深", linkPath, target)
				}
				if next == "" || strings.ContainsAny(next, "\\\x00") || strings.HasPrefix(next, "/") || hasDrivePrefix(next) {
					return fmt.Errorf("符号链接 %s 经 %s 指向非法目标 %q", linkPath, cur, next)
				}
				stack = stack[:len(stack)-1]
				queue = append(strings.Split(next, "/"), queue...)
			}
		}
	}
	return nil
}

// CheckFileName 检查 asset 名可以直接用作跨平台文件名：不为空，不是 . 或 ..，不含路径分隔符、控制字符、Windows 非法字符与保留名，不以空格或句点结尾。
func CheckFileName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("asset 名 %q 无效：不能为空或相对目录名", name)
	}
	for _, r := range name {
		if unicode.IsControl(r) || strings.ContainsRune(`/\<>:"|?*`, r) {
			return fmt.Errorf("asset 名 %q 无效：不能含路径分隔符、控制字符或非法文件名字符", name)
		}
	}
	if last := name[len(name)-1]; last == '.' || last == ' ' {
		return fmt.Errorf("asset 名 %q 无效：不能以空格或句点结尾", name)
	}
	stem, _, _ := strings.Cut(name, ".")
	if isWindowsReservedName(stem) {
		return fmt.Errorf("asset 名 %q 无效：不能使用 Windows 保留文件名", name)
	}
	return nil
}

func isWindowsReservedName(s string) bool {
	u := strings.ToUpper(s)
	switch u {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	return len(u) == 4 && (strings.HasPrefix(u, "COM") || strings.HasPrefix(u, "LPT")) && u[3] >= '1' && u[3] <= '9'
}

var compoundAssetExts = []string{
	".dSYM.tar.gz",
	".dSYM.tar.xz",
	".dSYM.tar.zst",
	".dSYM.tar.bz2",
	".dSYM.zip",
	".AppImage.zsync",
	".tar.bz2",
	".tar.zst",
	".tar.lz4",
	".tar.gz",
	".tar.xz",
	".tar.lz",
	".tar.Z",
}

func allASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func versionedSOExt(base string) string {
	idx := strings.LastIndex(base, ".so.")
	if idx <= 0 {
		return ""
	}
	rest := base[idx+len(".so."):]
	if rest == "" {
		return ""
	}
	for part := range strings.SplitSeq(rest, ".") {
		if !allASCIIDigits(part) {
			return ""
		}
	}
	return base[idx:]
}

func logicalFileExt(base string) string {
	if ext := versionedSOExt(base); ext != "" {
		return ext
	}
	for _, suf := range compoundAssetExts {
		if len(base) > len(suf) && strings.EqualFold(base[len(base)-len(suf):], suf) {
			return base[len(base)-len(suf):]
		}
	}
	rawExt := path.Ext(base)
	if rawExt == "" || rawExt == base || allASCIIDigits(rawExt[1:]) {
		return ""
	}
	return rawExt
}

func assetNoneFileName(name, srcPath string) string {
	ext := logicalFileExt(path.Base(srcPath))
	if ext == "" {
		return name
	}
	if len(name) > len(ext) && strings.EqualFold(name[len(name)-len(ext):], ext) {
		return name
	}
	return name + ext
}

// assetFileName 返回带扩展名的 asset 文件名。
func assetFileName(archive, name string, files []cas.FileEntry) (string, error) {
	if err := CheckFileName(name); err != nil {
		return "", err
	}
	var out string
	switch archive {
	case ArchiveZip:
		out = name + ".zip"
	case ArchiveNone:
		if len(files) != 1 || files[0].Symlink != "" {
			return "", fmt.Errorf("archive: none 要求输出恰好是一个文件，实际有 %d 个", len(files))
		}
		out = assetNoneFileName(name, files[0].Path)
	default:
		out = name + ".tar.gz"
	}
	if err := CheckFileName(out); err != nil {
		return "", err
	}
	return out, nil
}

// packer 从 CAS 取出文件写入包中，并保留一份原始文件供源仓库名检查。
type packer struct {
	store  cas.Store
	srcDir string
	mtime  time.Time
	origs  []string
}

// writeFile 创建 dst 并写入包内容，返回 sha256（hex）。
func (p *packer) writeFile(ctx context.Context, dst, archive string, files []cas.FileEntry) (string, error) {
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	bw := bufio.NewWriter(io.MultiWriter(f, h))
	switch archive {
	case ArchiveNone:
		err = p.copyTo(ctx, bw, files[0])
	case ArchiveZip:
		err = p.writeZip(ctx, bw, files)
	default:
		err = p.writeTarGz(ctx, bw, files)
	}
	if err == nil {
		err = bw.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (p *packer) writeZip(ctx context.Context, w io.Writer, files []cas.FileEntry) error {
	zw := zip.NewWriter(w)
	for _, fe := range files {
		hdr := &zip.FileHeader{Name: fe.Path, Method: zip.Deflate, Modified: p.mtime}
		mode := os.FileMode(0o644)
		if fe.Exec {
			mode = 0o755
		}
		if fe.Symlink != "" {
			mode = os.ModeSymlink | 0o777
		}
		hdr.SetMode(mode)
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		if fe.Symlink != "" {
			_, err = io.WriteString(fw, fe.Symlink)
		} else {
			err = p.copyTo(ctx, fw, fe)
		}
		if err != nil {
			return err
		}
	}
	return zw.Close()
}

func (p *packer) writeTarGz(ctx context.Context, w io.Writer, files []cas.FileEntry) error {
	gz, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}
	gz.ModTime = time.Time{}
	tw := tar.NewWriter(gz)
	dirs := map[string]bool{}
	for _, fe := range files {
		if err := p.writeTarEntry(ctx, tw, fe, dirs); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// writeTarEntry 写入一个文件（或符号链接），并在它之前补齐尚未写入的父目录条目。
func (p *packer) writeTarEntry(ctx context.Context, tw *tar.Writer, fe cas.FileEntry, dirs map[string]bool) error {
	var parents []string
	for d := path.Dir(fe.Path); d != "." && d != "/" && !dirs[d]; d = path.Dir(d) {
		dirs[d] = true
		parents = append(parents, d)
	}
	slices.Reverse(parents)
	for _, d := range parents {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d + "/", Mode: 0o755, ModTime: p.mtime, Format: tar.FormatPAX}); err != nil {
			return err
		}
	}
	hdr := &tar.Header{Name: fe.Path, Mode: 0o644, ModTime: p.mtime, Format: tar.FormatPAX}
	if fe.Exec {
		hdr.Mode = 0o755
	}
	if fe.Symlink != "" {
		hdr.Typeflag, hdr.Linkname, hdr.Mode = tar.TypeSymlink, fe.Symlink, 0o777
		return tw.WriteHeader(hdr)
	}
	hdr.Typeflag, hdr.Size = tar.TypeReg, fe.Size
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	return p.copyTo(ctx, tw, fe)
}

// copyTo 把文件从 CAS 解压到原始文件目录，再写入 w。
func (p *packer) copyTo(ctx context.Context, w io.Writer, fe cas.FileEntry) error {
	orig, err := p.extract(ctx, fe)
	if err != nil {
		return err
	}
	r, err := os.Open(orig)
	if err != nil {
		return err
	}
	defer r.Close()
	_, err = io.Copy(w, r)
	return err
}

// extract 把 CAS 中的文件保存为原始文件目录中的一个编号文件。
func (p *packer) extract(ctx context.Context, fe cas.FileEntry) (string, error) {
	dst := filepath.Join(p.srcDir, strconv.Itoa(len(p.origs)))
	rc, size, err := p.store.Get(ctx, fe.Digest)
	if err != nil {
		return "", fmt.Errorf("读取 %s：%w", fe.Path, err)
	}
	defer rc.Close()
	if size != fe.Size {
		return "", fmt.Errorf("文件 %s 声明大小 %d 与 CAS 对象实际大小 %d 不一致", fe.Path, fe.Size, size)
	}
	w, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(w, rc)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("解压 %s：%w", fe.Path, err)
	}
	if n != fe.Size {
		return "", fmt.Errorf("文件 %s 声明大小 %d 与实际读取大小 %d 不一致", fe.Path, fe.Size, n)
	}
	p.origs = append(p.origs, dst)
	return dst, nil
}

// WriteChecksums 在 dir 的 checksums 子目录中生成校验和文件（sha256sum 格式），返回对应的 asset。
func WriteChecksums(dir, name string, assets []Asset) (*Asset, error) {
	if err := CheckFileName(name); err != nil {
		return nil, fmt.Errorf("校验和文件名：%w", err)
	}
	sumDir, err := ensureSubDir(dir, "checksums")
	if err != nil {
		return nil, err
	}
	var b []byte
	for _, a := range assets {
		b = fmt.Appendf(b, "%s  %s\n", a.SHA256, a.Name)
	}
	p := filepath.Join(sumDir, name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return &Asset{Name: name, Path: p, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}, nil
}
