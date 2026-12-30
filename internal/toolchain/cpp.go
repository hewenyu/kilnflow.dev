package toolchain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/redact"
	"github.com/hewenyu/kilnflow.dev/internal/semver"
)

const (
	officialGitHubAPIBase = "https://api.github.com"
	cmakeGitHubRepo       = "Kitware/CMake"
	ninjaGitHubRepo       = "ninja-build/ninja"
	sccacheGitHubRepo     = "mozilla/sccache"
)

type githubRelease struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

func (ins *Installer) githubAPIScope() (*sourceScope, error) {
	d := ins.sources.Normalize().Default
	resolved := ResolvedSource{
		BaseURL:    officialGitHubAPIBase,
		Redacted:   officialGitHubAPIBase,
		IsOfficial: true,
	}
	if d != "" && d != SourceOfficial {
		proxied := d + "/" + officialGitHubAPIBase
		resolved = ResolvedSource{
			BaseURL:    proxied,
			Redacted:   redact.URL(proxied),
			IsOfficial: false,
		}
	}
	return ins.scopeFor(resolved)
}

func resolveGitHubReleaseVersion(ctx context.Context, ins *Installer, tool, repo, spec string) (string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", fmt.Errorf("无效的 %s 版本 %q", tool, spec)
	}
	if strings.EqualFold(spec, "latest") || strings.EqualFold(spec, "stable") {
		spec = "*"
	}
	if exactVersion(spec) {
		return strings.TrimPrefix(spec, "v"), nil
	}
	sc, err := ins.githubAPIScope()
	if err != nil {
		return "", err
	}
	idx := sc.ins.ghIndexFor(fmt.Sprintf("%s/repos/%s/releases?per_page=100", sc.cleanBase, repo))
	v, err := findInIndex(ctx, sc, idx, func(rels []githubRelease) (string, error) {
		return matchGitHubRelease(rels, tool, spec)
	})
	if err != nil {
		return "", sc.fail(StageIndex, true, err)
	}
	return v, nil
}

func matchGitHubRelease(rels []githubRelease, tool, spec string) (string, error) {
	versions := make([]string, 0, len(rels))
	for _, r := range rels {
		if r.Draft || r.Prerelease {
			continue
		}
		v := strings.TrimPrefix(strings.TrimSpace(r.TagName), "v")
		if v != "" {
			versions = append(versions, v)
		}
	}
	v, ok := semver.Latest(versions, func(v semver.Version) bool { return semver.MatchRange(spec, v) })
	if !ok {
		return "", notInIndexf("找不到满足 %q 的 %s 版本", spec, tool)
	}
	return v, nil
}

func parseSingleOrNamedSHA256(text, file string) string {
	if sum := shasum(text, file); sum != "" {
		if cas.ValidDigest(cas.DigestPrefix + strings.ToLower(sum)) {
			return strings.ToLower(sum)
		}
		return ""
	}
	fields := strings.Fields(text)
	if len(fields) == 1 && cas.ValidDigest(cas.DigestPrefix+strings.ToLower(fields[0])) {
		return strings.ToLower(fields[0])
	}
	return ""
}

func checkRegularExecutable(p string, chmodUnix bool) error {
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("发行包中缺少可执行文件 %s", filepath.Base(p))
	}
	if chmodUnix {
		return os.Chmod(p, 0o755) //nolint:gosec // runtime 二进制需要可执行位
	}
	return nil
}

type cmakeImporter struct{}

func (cmakeImporter) PlatformIndependent(context.Context, *Installer, string) (bool, error) {
	return false, nil
}

func (cmakeImporter) ResolveVersion(ctx context.Context, ins *Installer, spec string) (string, error) {
	return resolveGitHubReleaseVersion(ctx, ins, "CMake", cmakeGitHubRepo, spec)
}

func cmakeCandidates(version, platform string) (files []string, format string, err error) {
	goos, goarch, err := splitPlatform(platform)
	if err != nil {
		return nil, "", err
	}
	if strings.HasSuffix(platform, "/musl") {
		return nil, "", unsupportedPlatformf("没有 %s 平台的 CMake 发行包（官方 Linux 预编译包依赖 glibc）", platform)
	}
	switch goos {
	case "darwin":
		switch goarch {
		case "arm64":
			return []string{fmt.Sprintf("cmake-%s-macos-universal.tar.gz", version)}, formatTarGz, nil
		case "amd64":
			return []string{
				fmt.Sprintf("cmake-%s-macos-universal.tar.gz", version),
				fmt.Sprintf("cmake-%s-macos10.10-universal.tar.gz", version),
				fmt.Sprintf("cmake-%s-Darwin-x86_64.tar.gz", version),
			}, formatTarGz, nil
		}
	case "linux":
		switch goarch {
		case "amd64":
			return []string{
				fmt.Sprintf("cmake-%s-linux-x86_64.tar.gz", version),
				fmt.Sprintf("cmake-%s-Linux-x86_64.tar.gz", version),
			}, formatTarGz, nil
		case "arm64":
			return []string{
				fmt.Sprintf("cmake-%s-linux-aarch64.tar.gz", version),
				fmt.Sprintf("cmake-%s-Linux-aarch64.tar.gz", version),
			}, formatTarGz, nil
		}
	case "windows":
		switch goarch {
		case "amd64":
			return []string{
				fmt.Sprintf("cmake-%s-windows-x86_64.zip", version),
				fmt.Sprintf("cmake-%s-win64-x64.zip", version),
			}, formatZip, nil
		case "arm64":
			return []string{fmt.Sprintf("cmake-%s-windows-arm64.zip", version)}, formatZip, nil
		}
	}
	return nil, "", unsupportedPlatformf("没有 %s 平台的 CMake 发行包", platform)
}

func (c cmakeImporter) Artifact(ctx context.Context, ins *Installer, version, platform string) (artifact, error) {
	sc, err := ins.toolScope("cmake")
	if err != nil {
		return artifact{}, err
	}
	return c.artifactWith(ctx, sc, version, platform)
}

func (cmakeImporter) artifactWith(ctx context.Context, sc *sourceScope, version, platform string) (artifact, error) {
	cands, format, err := cmakeCandidates(version, platform)
	if err != nil {
		return artifact{}, sc.fail(StageChecksum, false, err)
	}
	base := fmt.Sprintf("%s/v%s/", sc.cleanBase, version)
	sums, err := sc.getText(ctx, fmt.Sprintf("%scmake-%s-SHA-256.txt", base, version))
	if err != nil {
		return artifact{}, sc.fail(StageChecksum, true, err)
	}
	for _, file := range cands {
		if sum := shasum(sums, file); sum != "" {
			return artifact{URL: base + file, SHA256: sum, Format: format, Strip: 1}, nil
		}
	}
	return artifact{}, sc.fail(StageChecksum, true, fmt.Errorf("cmake-%s-SHA-256.txt 中没有 %s", version, cands[0]))
}

func (cmakeImporter) Env(platform string) map[string]EnvSpec {
	if strings.HasPrefix(platform, "darwin/") {
		// Kitware 的 macOS 通用包把可执行文件放在 CMake.app/Contents/bin。
		return map[string]EnvSpec{"PATH": {PrependPaths: []string{"CMake.app/Contents/bin"}}}
	}
	return map[string]EnvSpec{"PATH": {PrependPaths: []string{"bin"}}}
}

func (cmakeImporter) PostExtract(dir, platform string) error {
	binDir := filepath.Join(dir, "bin")
	ext := ""
	switch {
	case strings.HasPrefix(platform, "darwin/"):
		binDir = filepath.Join(dir, "CMake.app", "Contents", "bin")
	case strings.HasPrefix(platform, "windows/"):
		ext = ".exe"
	}
	for _, tool := range []string{"cmake", "ctest", "cpack"} {
		if err := checkRegularExecutable(filepath.Join(binDir, tool+ext), false); err != nil {
			return err
		}
	}
	return nil
}

type ninjaImporter struct{}

func (ninjaImporter) PlatformIndependent(context.Context, *Installer, string) (bool, error) {
	return false, nil
}

func (ninjaImporter) ResolveVersion(ctx context.Context, ins *Installer, spec string) (string, error) {
	return resolveGitHubReleaseVersion(ctx, ins, "Ninja", ninjaGitHubRepo, spec)
}

func ninjaAsset(platform string) (string, error) {
	goos, goarch, err := splitPlatform(platform)
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(platform, "/musl") {
		return "", unsupportedPlatformf("没有 %s 平台的 Ninja 发行包（官方 Linux 预编译包依赖 glibc）", platform)
	}
	switch goos {
	case "darwin":
		if goarch == "arm64" || goarch == "amd64" {
			return "ninja-mac.zip", nil
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "ninja-linux.zip", nil
		case "arm64":
			return "ninja-linux-aarch64.zip", nil
		}
	case "windows":
		switch goarch {
		case "amd64":
			return "ninja-win.zip", nil
		case "arm64":
			return "ninja-winarm64.zip", nil
		}
	}
	return "", unsupportedPlatformf("没有 %s 平台的 Ninja 发行包", platform)
}

func (n ninjaImporter) Artifact(ctx context.Context, ins *Installer, version, platform string) (artifact, error) {
	sc, err := ins.toolScope("ninja")
	if err != nil {
		return artifact{}, err
	}
	return n.artifactWith(ctx, sc, version, platform)
}

func (ninjaImporter) artifactWith(_ context.Context, sc *sourceScope, version, platform string) (artifact, error) {
	file, err := ninjaAsset(platform)
	if err != nil {
		return artifact{}, sc.fail(StageMetadata, false, err)
	}
	// Ninja 的官方 zip 顶层直接包含单个可执行文件，无外层目录。
	return artifact{
		URL:                fmt.Sprintf("%s/v%s/%s", sc.cleanBase, version, file),
		NoUpstreamChecksum: true,
		Format:             formatZip,
		Strip:              0,
	}, nil
}

func (ninjaImporter) Env(string) map[string]EnvSpec {
	return map[string]EnvSpec{"PATH": {PrependPaths: []string{"."}}}
}

func (ninjaImporter) PostExtract(dir, platform string) error {
	if strings.HasPrefix(platform, "windows/") {
		return checkRegularExecutable(filepath.Join(dir, "ninja.exe"), false)
	}
	return checkRegularExecutable(filepath.Join(dir, "ninja"), true)
}

type sccacheImporter struct{}

func (sccacheImporter) PlatformIndependent(context.Context, *Installer, string) (bool, error) {
	return false, nil
}

func (sccacheImporter) ResolveVersion(ctx context.Context, ins *Installer, spec string) (string, error) {
	return resolveGitHubReleaseVersion(ctx, ins, "sccache", sccacheGitHubRepo, spec)
}

func sccacheTarget(platform string) (string, error) {
	goos, goarch, err := splitPlatform(platform)
	if err != nil {
		return "", err
	}
	parts := strings.Split(platform, "/")
	if len(parts) > 2 && (goos != "linux" || (parts[2] != "gnu" && parts[2] != "musl")) {
		return "", unsupportedPlatformf("没有 %s 平台的 sccache 发行包", platform)
	}
	var arch string
	switch goarch {
	case "arm64":
		arch = "aarch64"
	case "amd64":
		arch = "x86_64"
	default:
		return "", unsupportedPlatformf("没有 %s 平台的 sccache 发行包", platform)
	}
	switch goos {
	case "darwin":
		return arch + "-apple-darwin", nil
	case "linux":
		return arch + "-unknown-linux-musl", nil
	case "windows":
		return arch + "-pc-windows-msvc", nil
	default:
		return "", unsupportedPlatformf("没有 %s 平台的 sccache 发行包", platform)
	}
}

func (s sccacheImporter) Artifact(ctx context.Context, ins *Installer, version, platform string) (artifact, error) {
	sc, err := ins.toolScope("sccache")
	if err != nil {
		return artifact{}, err
	}
	return s.artifactWith(ctx, sc, version, platform)
}

func (sccacheImporter) artifactWith(ctx context.Context, sc *sourceScope, version, platform string) (artifact, error) {
	target, err := sccacheTarget(platform)
	if err != nil {
		return artifact{}, sc.fail(StageChecksum, false, err)
	}
	file := fmt.Sprintf("sccache-v%s-%s.%s", version, target, formatTarGz)
	base := fmt.Sprintf("%s/v%s/", sc.cleanBase, version)
	sums, err := sc.getText(ctx, base+file+".sha256")
	if err != nil {
		return artifact{}, sc.fail(StageChecksum, true, err)
	}
	sum := parseSingleOrNamedSHA256(sums, file)
	if sum == "" {
		return artifact{}, sc.fail(StageChecksum, true, fmt.Errorf("%s.sha256 中没有有效的 sha256", file))
	}
	return artifact{URL: base + file, SHA256: sum, Format: formatTarGz, Strip: 1}, nil
}

func (sccacheImporter) Env(string) map[string]EnvSpec {
	return map[string]EnvSpec{"PATH": {PrependPaths: []string{"."}}}
}

func (sccacheImporter) PostExtract(dir, platform string) error {
	if strings.HasPrefix(platform, "windows/") {
		return checkRegularExecutable(filepath.Join(dir, "sccache.exe"), false)
	}
	return checkRegularExecutable(filepath.Join(dir, "sccache"), true)
}

func parseCMakePresetsVersion(b []byte, rel string) (declared, bool) {
	var presets struct {
		CMakeMinimumRequired *struct {
			Major int `json:"major"`
			Minor int `json:"minor"`
			Patch int `json:"patch"`
		} `json:"cmakeMinimumRequired"`
	}
	if err := json.Unmarshal(b, &presets); err != nil || presets.CMakeMinimumRequired == nil {
		return declared{}, false
	}
	m := presets.CMakeMinimumRequired
	if m.Major <= 0 || m.Minor < 0 || m.Patch < 0 {
		return declared{}, false
	}
	spec := fmt.Sprintf(">=%d.%d.%d", m.Major, m.Minor, m.Patch)
	return declared{Spec: spec, File: rel, Source: rel + " cmakeMinimumRequired"}, true
}

func stripCMakeComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inQuote := false
	for i := 0; i < len(src); {
		ch := src[i]
		if inQuote {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				b.WriteByte(src[i+1])
				i += 2
				continue
			}
			if ch == '"' {
				inQuote = false
			}
			i++
			continue
		}
		if ch == '"' {
			inQuote = true
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '#' {
			if next, ok := skipCMakeBracketComment(src, i); ok {
				b.WriteByte(' ')
				i = next
				continue
			}
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

func skipCMakeBracketComment(src string, start int) (int, bool) {
	if start+2 >= len(src) || src[start] != '#' || src[start+1] != '[' {
		return 0, false
	}
	j := start + 2
	for j < len(src) && src[j] == '=' {
		j++
	}
	if j >= len(src) || src[j] != '[' {
		return 0, false
	}
	closeDelim := "]" + strings.Repeat("=", j-(start+2)) + "]"
	end := strings.Index(src[j+1:], closeDelim)
	if end < 0 {
		return len(src), true
	}
	return j + 1 + end + len(closeDelim), true
}

func isCMakeIdentByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func normalizeCMakeMinVersion(raw string) (string, bool) {
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	minPart, _, _ := strings.Cut(raw, "...")
	parts := strings.Split(minPart, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return "", false
	}
	if len(parts) == 4 {
		parts = parts[:3]
	}
	norm := strings.Join(parts, ".")
	if _, ok := semver.Parse(norm); !ok {
		return "", false
	}
	return ">=" + norm, true
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func parseCMakeListsVersion(b []byte, rel string) (declared, bool) {
	clean := stripCMakeComments(string(b))
	lower := asciiLower(clean)
	const kw = "cmake_minimum_required"
	for off := 0; off < len(lower); {
		idx := strings.Index(lower[off:], kw)
		if idx < 0 {
			return declared{}, false
		}
		pos := off + idx
		endKw := pos + len(kw)
		off = endKw
		if pos > 0 && isCMakeIdentByte(lower[pos-1]) {
			continue
		}
		if endKw < len(lower) && isCMakeIdentByte(lower[endKw]) {
			continue
		}
		j := endKw
		for j < len(clean) && (clean[j] == ' ' || clean[j] == '\t' || clean[j] == '\r' || clean[j] == '\n') {
			j++
		}
		if j >= len(clean) || clean[j] != '(' {
			continue
		}
		closeIdx := strings.IndexByte(clean[j+1:], ')')
		if closeIdx < 0 {
			return declared{}, false
		}
		args := strings.Fields(clean[j+1 : j+1+closeIdx])
		for i := 0; i+1 < len(args); i++ {
			if strings.EqualFold(args[i], "VERSION") {
				if spec, ok := normalizeCMakeMinVersion(args[i+1]); ok {
					return declared{Spec: spec, File: rel, Source: rel + " cmake_minimum_required"}, true
				}
			}
		}
	}
	return declared{}, false
}

func supportsDefaultLatest(name string) bool {
	return name == "ninja" || name == "sccache"
}

var errDeclNotFound = errors.New("not found")
