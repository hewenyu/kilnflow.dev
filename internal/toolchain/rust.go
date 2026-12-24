package toolchain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
)

const rustManifestVersionV2 = "2"

func rustCoreComponents() [5]string {
	return [5]string{
		"cargo",
		"clippy-preview",
		"rust-std",
		"rustc",
		"rustfmt-preview",
	}
}

type rustImporter struct{}

type resolvedRustManifest struct {
	spec      string
	cleanBase string
	manifest  *rustManifest
}

type rustGenerateSession struct {
	resolved []resolvedRustManifest
}

func (rustImporter) newGenerateSession() generateSession {
	return &rustGenerateSession{}
}

type rustManifest struct {
	ManifestVersion string             `toml:"manifest-version"`
	Date            string             `toml:"date"`
	Pkg             map[string]rustPkg `toml:"pkg"`
}

type rustPkg struct {
	Version string                   `toml:"version"`
	Target  map[string]rustPkgTarget `toml:"target"`
}

type rustPkgTarget struct {
	Available bool   `toml:"available"`
	URL       string `toml:"url"`
	Hash      string `toml:"hash"`
}

type rustSpecKind int

const (
	rustSpecExact rustSpecKind = iota
	rustSpecMinor
	rustSpecStable
	rustSpecChannel
	rustSpecPinnedChannel
)

type parsedRustSpec struct {
	kind         rustSpecKind
	channel      string
	date         string
	spec         string
	manifestPath string
}

func (rustImporter) PlatformIndependent(context.Context, string) (bool, error) { return false, nil }

func (rustImporter) platformIndependentWith(context.Context, *sourceScope, string) (bool, error) {
	return false, nil
}

func (rustImporter) resolveSourceTool() string { return "rust" }

func (r rustImporter) ResolveVersion(ctx context.Context, spec string) (string, error) {
	sc, err := defaultScope("rust")
	if err != nil {
		return "", err
	}
	return r.resolveVersionWith(ctx, sc, spec)
}

func resolveRustManifest(ctx context.Context, sc *sourceScope, spec string) (string, *rustManifest, error) {
	parsed, err := parseRustSpec(spec)
	if err != nil {
		return "", nil, sc.fail(StageMetadata, false, err)
	}
	m, err := fetchRustManifest(ctx, sc, parsed.manifestPath)
	if err != nil {
		return "", nil, err
	}
	v, err := validateRustManifestIdentity(m, parsed)
	if err != nil {
		return "", nil, sc.fail(StageVerify, false, err)
	}
	return v, m, nil
}

func (rustImporter) resolveVersionWith(ctx context.Context, sc *sourceScope, spec string) (string, error) {
	v, _, err := resolveRustManifest(ctx, sc, spec)
	return v, err
}

func (s *rustGenerateSession) resolveVersionWith(ctx context.Context, sc *sourceScope, spec string) (string, error) {
	v, m, err := resolveRustManifest(ctx, sc, spec)
	if err != nil {
		return "", err
	}
	s.resolved = append(s.resolved, resolvedRustManifest{
		spec:      strings.TrimSpace(spec),
		cleanBase: sc.cleanBase,
		manifest:  m,
	})
	return v, nil
}

func (r rustImporter) plan(ctx context.Context, version, platform string) (bundle, error) {
	sc, err := defaultScope("rust")
	if err != nil {
		return bundle{}, err
	}
	return r.planWith(ctx, sc, version, platform)
}

func planRustManifest(ctx context.Context, sc *sourceScope, version, platform string) (bundle, *rustManifest, string, error) {
	triple, err := rustTarget(platform)
	if err != nil {
		return bundle{}, nil, "", sc.fail(StageChecksum, false, err)
	}
	locked, err := parseRustLockedVersion(version)
	if err != nil {
		return bundle{}, nil, "", sc.fail(StageMetadata, false, err)
	}
	m, err := fetchRustManifest(ctx, sc, locked.manifestPath)
	if err != nil {
		return bundle{}, nil, "", err
	}
	if _, err := validateRustManifestIdentity(m, locked); err != nil {
		return bundle{}, nil, "", sc.fail(StageVerify, false, err)
	}
	b, err := buildRustBundle(m, sc, version, platform, triple)
	if err != nil {
		return bundle{}, nil, "", err
	}
	return b, m, triple, nil
}

func (rustImporter) planWith(ctx context.Context, sc *sourceScope, version, platform string) (bundle, error) {
	b, _, _, err := planRustManifest(ctx, sc, version, platform)
	return b, err
}

func (s *rustGenerateSession) planWith(ctx context.Context, sc *sourceScope, version, platform string) (bundle, error) {
	b, m, triple, err := planRustManifest(ctx, sc, version, platform)
	if err != nil {
		return bundle{}, err
	}
	for _, src := range s.resolved {
		if m.Date != src.manifest.Date {
			return bundle{}, sc.fail(StageVerify, false, fmt.Errorf("版本 %s 清单的发布日期为 %q，与 %s 清单的日期 %q 不一致", version, m.Date, src.spec, src.manifest.Date))
		}
		if gotVer, srcVer := strings.TrimSpace(m.Pkg["rust"].Version), strings.TrimSpace(src.manifest.Pkg["rust"].Version); gotVer != srcVer {
			return bundle{}, sc.fail(StageVerify, false, fmt.Errorf("版本 %s 清单的 pkg.rust.version 为 %q，与 %s 清单的 %q 不一致", version, gotVer, src.spec, srcVer))
		}
		srcBundle, _, err := assembleRustBundle(src.manifest, src.cleanBase, version, platform, triple)
		if err != nil {
			return bundle{}, sc.fail(StageVerify, false, fmt.Errorf("版本 %s 清单与 %s 清单不一致：%w", version, src.spec, err))
		}
		if b.Digest != srcBundle.Digest {
			return bundle{}, sc.fail(StageVerify, false, fmt.Errorf("版本 %s 清单在 %s 平台的组件摘要为 %s，与 %s 清单的 %s 不一致", version, platform, b.Digest, src.spec, srcBundle.Digest))
		}
	}
	return b, nil
}

func (s *rustGenerateSession) verifyReused(ctx context.Context, sc *sourceScope, version, platform, existingDigest string) error {
	b, err := s.planWith(ctx, sc, version, platform)
	if err != nil {
		return err
	}
	got := cas.DigestPrefix + strings.ToLower(b.Digest)
	if got != existingDigest {
		return sc.fail(StageVerify, false, fmt.Errorf("旧 lockfile 中 %s 平台的摘要为 %s，与版本 %s 清单的 %s 不一致", platform, existingDigest, version, got))
	}
	return nil
}

func (rustImporter) Env() map[string]EnvSpec {
	return map[string]EnvSpec{
		"PATH": {PrependPaths: []string{"bin"}},
	}
}

func (rustImporter) PostExtract(dir string) error {
	if err := os.Remove(filepath.Join(dir, "manifest.in")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	requiredBins := [4]string{
		"bin/rustc",
		"bin/cargo",
		"bin/cargo-clippy",
		"bin/rustfmt",
	}
	for _, rel := range requiredBins {
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			return fmt.Errorf("缺少 Rust 可执行文件 %s", rel)
		}
	}
	return nil
}

func rustTarget(platform string) (string, error) {
	goos, goarch, err := splitPlatform(platform)
	if err != nil {
		return "", err
	}
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return "aarch64-apple-darwin", nil
	case "darwin/amd64":
		return "x86_64-apple-darwin", nil
	case "linux/amd64":
		return "x86_64-unknown-linux-gnu", nil
	case "linux/arm64":
		return "aarch64-unknown-linux-gnu", nil
	default:
		return "", unsupportedPlatformf("没有 %s 平台的 Rust 发行包", platform)
	}
}

func parseRustSpec(raw string) (parsedRustSpec, error) {
	spec := strings.TrimSpace(raw)
	if spec == "" {
		return parsedRustSpec{}, errors.New("空的 Rust 版本声明")
	}
	if strings.ContainsAny(spec, " \t\r\n/\\?#") || strings.Contains(spec, "..") {
		return parsedRustSpec{}, fmt.Errorf("无效的 Rust 版本声明 %q", raw)
	}
	switch spec {
	case "stable":
		return parsedRustSpec{kind: rustSpecStable, spec: spec, manifestPath: "channel-rust-stable.toml"}, nil
	case "beta", "nightly":
		return parsedRustSpec{kind: rustSpecChannel, channel: spec, spec: spec, manifestPath: "channel-rust-" + spec + ".toml"}, nil
	}
	for _, ch := range []string{"stable", "beta", "nightly"} {
		if date, ok := strings.CutPrefix(spec, ch+"-"); ok && isValidRustDate(date) {
			if ch == "stable" {
				return parsedRustSpec{kind: rustSpecStable, date: date, spec: spec, manifestPath: date + "/channel-rust-stable.toml"}, nil
			}
			return parsedRustSpec{kind: rustSpecPinnedChannel, channel: ch, date: date, spec: spec, manifestPath: date + "/channel-rust-" + ch + ".toml"}, nil
		}
	}
	if isRustExactVersion(spec) {
		return parsedRustSpec{kind: rustSpecExact, spec: spec, manifestPath: "channel-rust-" + spec + ".toml"}, nil
	}
	if isRustMinorVersion(spec) {
		return parsedRustSpec{kind: rustSpecMinor, spec: spec, manifestPath: "channel-rust-" + spec + ".toml"}, nil
	}
	for _, suffix := range []string{"-apple-darwin", "-unknown-linux-", "-pc-windows-"} {
		if strings.Contains(spec, suffix) {
			return parsedRustSpec{}, fmt.Errorf("不支持在 Rust 版本 %q 中附带目标三元组，请只写版本号或通道名（由 workflow 平台决定架构）", raw)
		}
	}
	return parsedRustSpec{}, fmt.Errorf("无法解析 Rust 版本 %q（支持 1.85.0、1.85、stable、beta-YYYY-MM-DD、nightly-YYYY-MM-DD）", raw)
}

func parseRustLockedVersion(version string) (parsedRustSpec, error) {
	version = strings.TrimSpace(version)
	if isRustExactVersion(version) {
		return parsedRustSpec{kind: rustSpecExact, spec: version, manifestPath: "channel-rust-" + version + ".toml"}, nil
	}
	for _, ch := range []string{"beta", "nightly"} {
		if date, ok := strings.CutPrefix(version, ch+"-"); ok && isValidRustDate(date) {
			return parsedRustSpec{kind: rustSpecPinnedChannel, channel: ch, date: date, spec: version, manifestPath: date + "/channel-rust-" + ch + ".toml"}, nil
		}
	}
	return parsedRustSpec{}, fmt.Errorf("lockfile 中的 Rust 版本 %q 无效", version)
}

func rustManifestPathForLocked(version string) (string, error) {
	locked, err := parseRustLockedVersion(version)
	if err != nil {
		return "", err
	}
	return locked.manifestPath, nil
}

func fetchRustManifest(ctx context.Context, sc *sourceScope, manifestPath string) (*rustManifest, error) {
	text, err := sc.getText(ctx, sc.cleanBase+"/"+manifestPath)
	if err != nil {
		return nil, sc.fail(StageChecksum, true, err)
	}
	var m rustManifest
	if _, err := toml.Decode(text, &m); err != nil {
		var raw map[string]any
		if _, syntaxErr := toml.Decode(text, &raw); syntaxErr == nil {
			return nil, sc.fail(StageVerify, false, fmt.Errorf("解析 %s：%w", manifestPath, err))
		}
		return nil, sc.fail(StageChecksum, true, fmt.Errorf("解析 %s：%w", manifestPath, err))
	}
	if m.ManifestVersion != rustManifestVersionV2 {
		return nil, sc.fail(StageVerify, false, fmt.Errorf("%s 的 manifest-version 为 %q，期望 %q", manifestPath, m.ManifestVersion, rustManifestVersionV2))
	}
	return &m, nil
}

func validateRustManifestIdentity(m *rustManifest, parsed parsedRustSpec) (string, error) {
	if !isValidRustDate(m.Date) {
		return "", fmt.Errorf("清单中的发布日期 %q 无效", m.Date)
	}
	rawVer := ""
	if pkg, ok := m.Pkg["rust"]; ok {
		rawVer = pkg.Version
	}
	fields := strings.Fields(rawVer)
	ver := ""
	if len(fields) > 0 {
		ver = fields[0]
	}
	switch parsed.kind {
	case rustSpecChannel:
		if !isRustChannelVersion(ver, parsed.channel) {
			return "", fmt.Errorf("清单中的 pkg.rust.version %q 不属于 %s 通道", rawVer, parsed.channel)
		}
		return parsed.channel + "-" + m.Date, nil
	case rustSpecPinnedChannel:
		if m.Date != parsed.date {
			return "", fmt.Errorf("清单日期为 %q，与 %s 不一致", m.Date, parsed.spec)
		}
		if !isRustChannelVersion(ver, parsed.channel) {
			return "", fmt.Errorf("清单中的 pkg.rust.version %q 不属于 %s 通道", rawVer, parsed.channel)
		}
		return parsed.channel + "-" + parsed.date, nil
	default:
		if parsed.date != "" && m.Date != parsed.date {
			return "", fmt.Errorf("清单日期为 %q，与 %s 不一致", m.Date, parsed.spec)
		}
		if !isRustExactVersion(ver) {
			return "", fmt.Errorf("清单中的 pkg.rust.version %q 无效", rawVer)
		}
		if parsed.kind == rustSpecExact && ver != parsed.spec {
			return "", fmt.Errorf("清单版本为 %s，与声明的 %s 不一致", ver, parsed.spec)
		}
		if parsed.kind == rustSpecMinor && !strings.HasPrefix(ver, parsed.spec+".") {
			return "", fmt.Errorf("清单版本 %s 不属于 %s 系列", ver, parsed.spec)
		}
		return ver, nil
	}
}

func isRustChannelVersion(ver, channel string) bool {
	base, rest, ok := strings.Cut(ver, "-")
	if !ok || !isRustExactVersion(base) {
		return false
	}
	switch channel {
	case "nightly":
		return rest == "nightly"
	case "beta":
		if rest == "beta" {
			return true
		}
		num, hasDot := strings.CutPrefix(rest, "beta.")
		return hasDot && isUnsignedDigits(num)
	default:
		return false
	}
}

func buildRustBundle(m *rustManifest, sc *sourceScope, version, platform, triple string) (bundle, error) {
	b, stage, err := assembleRustBundle(m, sc.cleanBase, version, platform, triple)
	if err != nil {
		return bundle{}, sc.fail(stage, false, err)
	}
	return b, nil
}

func assembleRustBundle(m *rustManifest, cleanBase, version, platform, triple string) (bundle, string, error) {
	comps := rustCoreComponents()
	parts := make([]artifact, 0, len(comps))
	hashes := make(map[string]string, len(comps))
	for _, comp := range comps {
		pkg, ok := m.Pkg[comp]
		if !ok {
			return bundle{}, StageVerify, fmt.Errorf("清单中缺少组件 %s（Rust %s）", comp, version)
		}
		t, ok := pkg.Target[triple]
		if !ok || !t.Available {
			return bundle{}, StageChecksum, fmt.Errorf("没有 %s（%s）平台的 Rust %s 组件 %s", platform, triple, version, comp)
		}
		hash := strings.ToLower(strings.TrimSpace(t.Hash))
		if !cas.ValidDigest(cas.DigestPrefix + hash) {
			return bundle{}, StageVerify, fmt.Errorf("组件 %s 的 sha256 %q 无效", comp, t.Hash)
		}
		pkgURL, err := resolveRustPackageURL(t.URL, cleanBase)
		if err != nil {
			return bundle{}, StageVerify, fmt.Errorf("组件 %s：%w", comp, err)
		}
		hashes[comp] = hash
		parts = append(parts, artifact{
			URL:    pkgURL,
			SHA256: hash,
			Format: formatTarGz,
			Strip:  2,
		})
	}
	return bundle{Digest: rustBundleDigest(hashes), Parts: parts}, "", nil
}

func resolveRustPackageURL(rawURL, cleanBase string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", errors.New("清单缺少组件下载地址")
	}
	baseURL, err := url.Parse(cleanBase)
	if err != nil || (baseURL.Scheme != "https" && baseURL.Scheme != "http") || baseURL.Hostname() == "" {
		return "", errors.New("生效下载源地址无效")
	}

	var rel string
	switch {
	case strings.HasPrefix(rawURL, OfficialRustSource+"/"):
		rel = strings.TrimPrefix(rawURL, OfficialRustSource+"/")
	case strings.HasPrefix(rawURL, "dist/"):
		rel = strings.TrimPrefix(rawURL, "dist/")
	case strings.HasPrefix(rawURL, cleanBase+"/"):
		rel = strings.TrimPrefix(rawURL, cleanBase+"/")
	default:
		return "", errors.New("清单中的组件下载地址不在当前生效下载源下")
	}

	if err := validateRustRelativePath(rel); err != nil {
		return "", err
	}
	resolved := cleanBase + "/" + rel
	u, err := url.Parse(resolved)
	if err != nil || u.Scheme != baseURL.Scheme || !strings.EqualFold(u.Host, baseURL.Host) || u.User != nil {
		return "", errors.New("清单中的组件下载地址不在当前生效下载源下")
	}
	basePrefix := strings.TrimRight(baseURL.Path, "/") + "/"
	if !strings.HasPrefix(u.Path, basePrefix) || strings.Contains(u.Path, "..") || !strings.HasSuffix(u.Path, "."+formatTarGz) {
		return "", errors.New("清单中的组件归档路径无效")
	}
	return resolved, nil
}

func validateRustRelativePath(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsAny(rel, "\\?# \t\r\n") || !strings.HasSuffix(rel, "."+formatTarGz) {
		return errors.New("清单中的组件归档路径无效")
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("清单中的组件归档路径无效")
		}
		decoded, err := url.PathUnescape(seg)
		if err != nil || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, `/\`) {
			return errors.New("清单中的组件归档路径无效")
		}
	}
	return nil
}

func rustBundleDigest(hashes map[string]string) string {
	h := sha256.New()
	for _, comp := range rustCoreComponents() {
		fmt.Fprintf(h, "%s=%s\n", comp, strings.ToLower(hashes[comp]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isValidRustDate(s string) bool {
	if len(s) != len("2006-01-02") {
		return false
	}
	t, err := time.Parse("2006-01-02", s)
	return err == nil && t.Format("2006-01-02") == s
}

func isRustExactVersion(s string) bool {
	parts := strings.Split(s, ".")
	return len(parts) == 3 && isUnsignedDigits(parts[0]) && isUnsignedDigits(parts[1]) && isUnsignedDigits(parts[2])
}

func isRustMinorVersion(s string) bool {
	parts := strings.Split(s, ".")
	return len(parts) == 2 && isUnsignedDigits(parts[0]) && isUnsignedDigits(parts[1])
}

func isUnsignedDigits(s string) bool {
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
