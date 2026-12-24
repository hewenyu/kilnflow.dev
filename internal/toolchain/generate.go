package toolchain

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/redact"
)

// Generate 使用默认官方源为 needs 中的每个 runtime（名称 → 平台列表）生成 lockfile。
// 版本来自项目文件中的声明（查找规则见 declFinder）；old 中版本相同、平台已存在的条目直接沿用。
func Generate(ctx context.Context, repoDir string, needs map[string][]string, old *Lock, logf func(string, ...any)) (*Lock, error) {
	return defaultInstaller.Generate(ctx, repoDir, needs, old, logf)
}

// Generate 使用 ins 配置的下载源为 needs 中的每个 runtime 生成 lockfile。
func (ins *Installer) Generate(ctx context.Context, repoDir string, needs map[string][]string, old *Lock, logf func(string, ...any)) (*Lock, error) {
	finder, err := newDeclFinder(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	lock := &Lock{Entries: map[string]*LockEntry{}}
	for _, name := range slices.Sorted(maps.Keys(needs)) {
		imp, ok := importers[name]
		if !ok {
			return nil, fmt.Errorf("runtime %s 不是内置 runtime（只支持 %s）", name, strings.Join(BuiltinNames(), "、"))
		}
		cands, err := finder.find(name)
		if err != nil {
			return nil, err
		}
		version, err := sameVersion(ctx, ins, imp, name, cands)
		if err != nil {
			return nil, err
		}
		logf("%s %s（来自 %s）", name, version, describe(cands))
		var prev *LockEntry
		if old != nil {
			if p := old.Entries[name]; p != nil && p.Version == version {
				prev = p
			}
		}
		plats := needs[name]
		independent, _, err := withSourceFallback(ctx, ins, name, func(sc *sourceScope) (bool, error) {
			return imp.platformIndependentWith(ctx, sc, version)
		})
		if err != nil {
			return nil, err
		}
		if independent {
			plats = []string{anyPlatform}
		}
		e, err := ins.lockEntry(ctx, imp, name, version, plats, prev, logf)
		if err != nil {
			return nil, err
		}
		lock.Entries[name] = e
	}
	return lock, nil
}

// lockEntry 计算一个 runtime 在各平台上的 digest；prev 中已有的平台直接沿用。
func (ins *Installer) lockEntry(ctx context.Context, imp importer, name, version string, plats []string, prev *LockEntry, logf func(string, ...any)) (*LockEntry, error) {
	e := &LockEntry{Name: name, Version: version, Platforms: map[string]string{}}
	for _, p := range plats {
		p = platformBase(p)
		if prev != nil && prev.Platforms[p] != "" {
			e.Platforms[p] = prev.Platforms[p]
			continue
		}
		digest, _, err := withSourceFallback(ctx, ins, name, func(sc *sourceScope) (string, error) {
			b, err := imp.planWith(ctx, sc, version, p)
			if err != nil {
				return "", err
			}
			if b.Digest != "" {
				d := cas.DigestPrefix + strings.ToLower(b.Digest)
				if !cas.ValidDigest(d) {
					return "", sc.fail(StageVerify, false, fmt.Errorf("%s 的 sha256 %q 无效", redact.URL(b.Parts[0].URL), b.Digest))
				}
				return d, nil
			}
			if len(b.Parts) != 1 {
				return "", sc.fail(StageMetadata, false, fmt.Errorf("runtime %s 未提供清单摘要", name))
			}
			art := b.Parts[0]
			logf("  下载 %s 计算 sha256 …", redact.URL(art.URL))
			d, err := hashURLWith(ctx, sc, art.URL, art.Integrity)
			if err != nil {
				return "", err
			}
			if !cas.ValidDigest(d) {
				return "", sc.fail(StageVerify, false, fmt.Errorf("%s 的 sha256 %q 无效", redact.URL(art.URL), d))
			}
			return d, nil
		})
		if err != nil {
			return nil, err
		}
		e.Platforms[p] = digest
		logf("  %s = %s", p, digest)
	}
	return e, nil
}
