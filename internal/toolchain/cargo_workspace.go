package toolchain

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

type repoFS struct {
	root    string
	visible map[string]bool
}

func (r repoFS) readFile(rel string) ([]byte, bool, error) {
	rel = path.Clean(rel)
	if r.visible != nil && !r.visible[rel] {
		return nil, false, nil
	}
	full := filepath.Join(r.root, filepath.FromSlash(rel))
	b, err := os.ReadFile(full)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(full); lerr == nil {
			return nil, false, fmt.Errorf("读取 %s：%w", rel, err)
		}
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("读取 %s：%w", rel, err)
	}
	return b, true, nil
}

func (r repoFS) expandCargoGlobDirs(wsDir, pattern string, excludes []string) ([]string, error) {
	if r.visible != nil {
		var out []string
		for _, rel := range slices.Sorted(maps.Keys(r.visible)) {
			if path.Base(rel) != "Cargo.toml" {
				continue
			}
			dir := path.Dir(rel)
			relFromWS := relFromDir(wsDir, dir)
			if isCargoExcluded(excludes, relFromWS) {
				continue
			}
			if matchCargoGlob(pattern, relFromWS) {
				out = append(out, dir)
			}
		}
		return out, nil
	}
	pat := cleanCargoRel(pattern)
	var segs []string
	if pat != "." {
		segs = strings.Split(pat, "/")
	}
	seen := map[string]bool{}
	var out []string
	if err := r.expandGlobSegments(wsDir, wsDir, segs, excludes, seen, &out); err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

func (r repoFS) expandGlobSegments(wsDir, curDir string, segs, excludes []string, seen map[string]bool, out *[]string) error {
	if curDir != "." && !filepath.IsLocal(filepath.FromSlash(curDir)) {
		return nil
	}
	if curDir != wsDir && isCargoExcluded(excludes, relFromDir(wsDir, curDir)) {
		return nil
	}
	if len(segs) == 0 {
		if seen[curDir] {
			return nil
		}
		manifestRel := path.Join(curDir, "Cargo.toml")
		if _, err := os.Lstat(filepath.Join(r.root, filepath.FromSlash(manifestRel))); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("读取 %s：%w", manifestRel, err)
		}
		seen[curDir] = true
		*out = append(*out, curDir)
		return nil
	}
	seg := segs[0]
	rest := segs[1:]
	if seg == "**" {
		if err := r.expandGlobSegments(wsDir, curDir, rest, excludes, seen, out); err != nil {
			return err
		}
		return r.walkMatchingSubdirs(wsDir, curDir, "*", segs, excludes, seen, out, true)
	}
	if !isCargoGlob(seg) {
		next := path.Clean(path.Join(curDir, seg))
		return r.expandGlobSegments(wsDir, next, rest, excludes, seen, out)
	}
	return r.walkMatchingSubdirs(wsDir, curDir, seg, rest, excludes, seen, out, false)
}

func (r repoFS) walkMatchingSubdirs(wsDir, curDir, segPat string, nextSegs, excludes []string, seen map[string]bool, out *[]string, recursive bool) error {
	dirFull := filepath.Join(r.root, filepath.FromSlash(curDir))
	info, err := os.Stat(dirFull)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取 %s：%w", curDir, err)
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(dirFull)
	if err != nil {
		return fmt.Errorf("读取 %s：%w", curDir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if recursive && name == ".git" {
			continue
		}
		if !matchCargoSegment(segPat, name) {
			continue
		}
		next := path.Join(curDir, name)
		if isCargoExcluded(excludes, relFromDir(wsDir, next)) {
			continue
		}
		isDir := e.IsDir()
		if !isDir && e.Type()&fs.ModeSymlink != 0 {
			st, statErr := os.Stat(filepath.Join(dirFull, name))
			if statErr != nil {
				continue
			}
			isDir = st.IsDir()
		}
		if !isDir {
			continue
		}
		if err := r.expandGlobSegments(wsDir, next, nextSegs, excludes, seen, out); err != nil {
			return err
		}
	}
	return nil
}

type cargoTargetDeps struct {
	Dependencies      map[string]any `toml:"dependencies"`
	DevDependencies   map[string]any `toml:"dev-dependencies"`
	LegacyDevDeps     map[string]any `toml:"dev_dependencies"`
	BuildDependencies map[string]any `toml:"build-dependencies"`
	LegacyBuildDeps   map[string]any `toml:"build_dependencies"`
}

type cargoWorkspaceManifest struct {
	Package struct {
		Name    string `toml:"name"`
		Edition any    `toml:"edition"`
	} `toml:"package"`
	Workspace struct {
		Members      []string       `toml:"members"`
		Exclude      []string       `toml:"exclude"`
		Dependencies map[string]any `toml:"dependencies"`
		Package      struct {
			Edition     string `toml:"edition"`
			RustVersion string `toml:"rust-version"`
		} `toml:"package"`
	} `toml:"workspace"`
	Dependencies      map[string]any             `toml:"dependencies"`
	DevDependencies   map[string]any             `toml:"dev-dependencies"`
	LegacyDevDeps     map[string]any             `toml:"dev_dependencies"`
	BuildDependencies map[string]any             `toml:"build-dependencies"`
	LegacyBuildDeps   map[string]any             `toml:"build_dependencies"`
	Target            map[string]cargoTargetDeps `toml:"target"`
}

func resolveCargoWorkspaceRustVersion(rfs repoFS, memberRel, explicitWSPath string) (declared, error) {
	memberDir := path.Dir(memberRel)
	if explicitWSPath != "" {
		wsDir := path.Clean(path.Join(memberDir, strings.ReplaceAll(explicitWSPath, `\`, "/")))
		if wsDir != "." && !filepath.IsLocal(filepath.FromSlash(wsDir)) {
			return declared{}, fmt.Errorf("解析 %s（package.workspace）：路径 %q 超出仓库根目录", memberRel, explicitWSPath)
		}
		wsRel := path.Join(wsDir, "Cargo.toml")
		d, matched, _, err := readCargoWorkspaceRustVersion(rfs, wsDir, wsRel, memberDir, memberRel, true)
		if err != nil {
			return declared{}, err
		}
		if !matched {
			return declared{}, fmt.Errorf("解析 %s：找不到 package.workspace 指向的 %s", memberRel, wsRel)
		}
		return d, nil
	}
	if memberDir == "." {
		return declared{}, fmt.Errorf("解析 %s：使用了 package.rust-version.workspace = true，但未找到所属工作区的 workspace.package.rust-version", memberRel)
	}
	for cur := path.Dir(memberDir); ; cur = path.Dir(cur) {
		wsRel := path.Join(cur, "Cargo.toml")
		d, matched, stop, err := readCargoWorkspaceRustVersion(rfs, cur, wsRel, memberDir, memberRel, false)
		if err != nil {
			return declared{}, err
		}
		if matched {
			return d, nil
		}
		if stop || cur == "." {
			break
		}
	}
	return declared{}, fmt.Errorf("解析 %s：使用了 package.rust-version.workspace = true，但未找到所属工作区的 workspace.package.rust-version", memberRel)
}

func readCargoWorkspaceRustVersion(rfs repoFS, wsDir, wsRel, memberDir, memberRel string, explicit bool) (declared, bool, bool, error) {
	b, ok, err := rfs.readFile(wsRel)
	if err != nil {
		return declared{}, false, true, err
	}
	if !ok {
		return declared{}, false, false, nil
	}
	var cfg cargoWorkspaceManifest
	md, err := toml.Decode(string(b), &cfg)
	if err != nil {
		return declared{}, false, true, fmt.Errorf("解析 %s：%w", wsRel, err)
	}
	if !md.IsDefined("workspace") {
		if explicit {
			return declared{}, false, true, fmt.Errorf("解析 %s：未定义 [workspace]", wsRel)
		}
		return declared{}, false, false, nil
	}
	isMember, excluded, err := checkCargoWorkspaceMembership(rfs, wsDir, &cfg, md, memberDir)
	if err != nil {
		return declared{}, false, true, err
	}
	if !isMember {
		if !explicit && excluded {
			return declared{}, false, false, nil
		}
		return declared{}, false, true, fmt.Errorf("解析 %s：%s 不是 %s 工作区的成员", memberRel, memberDir, wsRel)
	}
	if !md.IsDefined("workspace", "package", "rust-version") {
		return declared{}, false, true, fmt.Errorf("解析 %s：未定义 workspace.package.rust-version", wsRel)
	}
	s := strings.TrimSpace(cfg.Workspace.Package.RustVersion)
	if s == "" {
		return declared{}, false, true, fmt.Errorf("解析 %s（workspace.package.rust-version）：不能为空", wsRel)
	}
	return declared{Spec: s, File: wsRel, Source: wsRel + " workspace.package.rust-version"}, true, true, nil
}

func checkCargoWorkspaceMembership(rfs repoFS, wsDir string, cfg *cargoWorkspaceManifest, md toml.MetaData, memberDir string) (isMember, excluded bool, err error) {
	relFromWS := relFromDir(wsDir, memberDir)
	for _, m := range cfg.Workspace.Members {
		if !isCargoGlob(m) && path.Clean(path.Join(wsDir, cleanCargoRel(m))) == memberDir {
			return true, false, nil
		}
	}
	for _, ex := range cfg.Workspace.Exclude {
		if matchCargoExclude(ex, relFromWS) {
			return false, true, nil
		}
	}
	for _, m := range cfg.Workspace.Members {
		if isCargoGlob(m) && matchCargoGlob(m, relFromWS) {
			return true, false, nil
		}
	}
	viaDep, err := isCargoPathDepMember(rfs, wsDir, cfg, md, memberDir)
	return viaDep, false, err
}

func isCargoPathDepMember(rfs repoFS, wsDir string, cfg *cargoWorkspaceManifest, md toml.MetaData, targetDir string) (bool, error) {
	seeds, err := cargoWorkspaceSeeds(rfs, wsDir, cfg, md)
	if err != nil {
		return false, err
	}
	visited := make(map[string]bool, len(seeds))
	queue := make([]string, 0, len(seeds))
	enqueue := func(dir string) {
		if dir == "" || visited[dir] {
			return
		}
		if dir != "." && !filepath.IsLocal(filepath.FromSlash(dir)) {
			return
		}
		visited[dir] = true
		queue = append(queue, dir)
	}
	for _, s := range seeds {
		enqueue(s)
	}
	for len(queue) > 0 {
		curDir := queue[0]
		queue = queue[1:]
		deps, err := cargoPackagePathDeps(rfs, wsDir, curDir, cfg)
		if err != nil {
			return false, err
		}
		for _, depDir := range deps {
			if depDir != "." && !filepath.IsLocal(filepath.FromSlash(depDir)) {
				continue
			}
			if isCargoExcluded(cfg.Workspace.Exclude, relFromDir(wsDir, depDir)) {
				continue
			}
			if depDir == targetDir {
				return true, nil
			}
			enqueue(depDir)
		}
	}
	return false, nil
}

func cargoWorkspaceSeeds(rfs repoFS, wsDir string, cfg *cargoWorkspaceManifest, md toml.MetaData) ([]string, error) {
	var seeds []string
	if md.IsDefined("package") {
		seeds = append(seeds, wsDir)
	}
	var globs []string
	for _, m := range cfg.Workspace.Members {
		if isCargoGlob(m) {
			globs = append(globs, m)
			continue
		}
		dir := path.Clean(path.Join(wsDir, cleanCargoRel(m)))
		if dir == "." || filepath.IsLocal(filepath.FromSlash(dir)) {
			seeds = append(seeds, dir)
		}
	}
	for _, g := range globs {
		dirs, err := rfs.expandCargoGlobDirs(wsDir, g, cfg.Workspace.Exclude)
		if err != nil {
			return nil, err
		}
		seeds = append(seeds, dirs...)
	}
	return seeds, nil
}

func cargoPackagePathDeps(rfs repoFS, wsDir, curDir string, wsCfg *cargoWorkspaceManifest) ([]string, error) {
	if curDir == wsDir {
		return collectCargoManifestPathDeps(curDir, wsDir, wsCfg, wsCfg), nil
	}
	curRel := path.Join(curDir, "Cargo.toml")
	b, ok, err := rfs.readFile(curRel)
	if err != nil || !ok {
		return nil, err
	}
	var m cargoWorkspaceManifest
	md, err := toml.Decode(string(b), &m)
	if err != nil {
		return nil, fmt.Errorf("解析 %s：%w", curRel, err)
	}
	if md.IsDefined("workspace") {
		return nil, nil
	}
	return collectCargoManifestPathDeps(curDir, wsDir, &m, wsCfg), nil
}

func collectCargoManifestPathDeps(curDir, wsDir string, m, wsCfg *cargoWorkspaceManifest) []string {
	wsDeps := wsCfg.Workspace.Dependencies
	allowLegacy := cargoAllowsLegacyDeps(m.Package.Edition, wsCfg.Workspace.Package.Edition)
	var out []string
	appendDeps := func(deps map[string]any) {
		for _, key := range slices.Sorted(maps.Keys(deps)) {
			tbl, ok := deps[key].(map[string]any)
			if !ok {
				continue
			}
			if p, ok := tbl["path"].(string); ok && strings.TrimSpace(p) != "" {
				out = append(out, path.Clean(path.Join(curDir, cleanCargoRel(p))))
				continue
			}
			if ws, ok := tbl["workspace"].(bool); ok && ws {
				if wsTbl, ok := wsDeps[key].(map[string]any); ok {
					if p, ok := wsTbl["path"].(string); ok && strings.TrimSpace(p) != "" {
						out = append(out, path.Clean(path.Join(wsDir, cleanCargoRel(p))))
					}
				}
			}
		}
	}
	appendDeps(m.Dependencies)
	appendDeps(pickCargoDepTable(m.DevDependencies, m.LegacyDevDeps, allowLegacy))
	appendDeps(pickCargoDepTable(m.BuildDependencies, m.LegacyBuildDeps, allowLegacy))
	for _, targetKey := range slices.Sorted(maps.Keys(m.Target)) {
		t := m.Target[targetKey]
		appendDeps(t.Dependencies)
		appendDeps(pickCargoDepTable(t.DevDependencies, t.LegacyDevDeps, allowLegacy))
		appendDeps(pickCargoDepTable(t.BuildDependencies, t.LegacyBuildDeps, allowLegacy))
	}
	return out
}

func pickCargoDepTable(canonical, legacy map[string]any, allowLegacy bool) map[string]any {
	if canonical != nil {
		return canonical
	}
	if allowLegacy {
		return legacy
	}
	return nil
}

func cargoAllowsLegacyDeps(pkgEdition any, wsEdition string) bool {
	ed := ""
	switch v := pkgEdition.(type) {
	case string:
		ed = strings.TrimSpace(v)
	case map[string]any:
		if ws, ok := v["workspace"].(bool); ok && ws {
			ed = strings.TrimSpace(wsEdition)
		}
	}
	if ed == "" {
		return true
	}
	year, err := strconv.Atoi(ed)
	return err == nil && year < 2024
}

func isCargoExcluded(excludes []string, rel string) bool {
	for _, ex := range excludes {
		if matchCargoExclude(ex, rel) {
			return true
		}
	}
	return false
}

func isCargoGlob(pattern string) bool {
	return strings.ContainsAny(pattern, "*?[")
}

func relFromDir(fromDir, toDir string) string {
	r, err := filepath.Rel(filepath.FromSlash(fromDir), filepath.FromSlash(toDir))
	if err != nil {
		return toDir
	}
	return filepath.ToSlash(r)
}

func cleanCargoRel(p string) string {
	return path.Clean(strings.TrimSpace(strings.ReplaceAll(p, `\`, "/")))
}

func matchCargoGlob(pattern, target string) bool {
	pat := cleanCargoRel(pattern)
	tgt := cleanCargoRel(target)
	if pat == "." {
		return tgt == "."
	}
	return matchGlobSegments(strings.Split(pat, "/"), strings.Split(tgt, "/"))
}

func matchGlobSegments(pat, tgt []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			pat = pat[1:]
			if len(pat) == 0 {
				return true
			}
			for i := 0; i <= len(tgt); i++ {
				if matchGlobSegments(pat, tgt[i:]) {
					return true
				}
			}
			return false
		}
		if len(tgt) == 0 {
			return false
		}
		if !matchCargoSegment(pat[0], tgt[0]) {
			return false
		}
		pat, tgt = pat[1:], tgt[1:]
	}
	return len(tgt) == 0
}

func matchCargoSegment(pattern, name string) bool {
	pat := []rune(pattern)
	str := []rune(name)
	pi, si := 0, 0
	starPat, starStr := -1, 0
	for si < len(str) {
		if pi < len(pat) {
			switch pat[pi] {
			case '*':
				starPat = pi
				starStr = si
				pi++
				continue
			case '?':
				pi++
				si++
				continue
			case '[':
				nextPi, ok, valid := matchCargoCharClass(pat, pi, str[si])
				if !valid {
					return false
				}
				if ok {
					pi = nextPi
					si++
					continue
				}
			default:
				if pat[pi] == str[si] {
					pi++
					si++
					continue
				}
			}
		}
		if starPat >= 0 {
			pi = starPat + 1
			starStr++
			si = starStr
			continue
		}
		return false
	}
	for pi < len(pat) && pat[pi] == '*' {
		pi++
	}
	return pi == len(pat)
}

func matchCargoCharClass(pat []rune, start int, ch rune) (next int, matched, valid bool) {
	i := start + 1
	if i >= len(pat) {
		return 0, false, false
	}
	negate := false
	if pat[i] == '!' {
		negate = true
		i++
	}
	if i >= len(pat) {
		return 0, false, false
	}
	closeIdx := -1
	for j := i; j < len(pat); j++ {
		if pat[j] == ']' && j > i {
			closeIdx = j
			break
		}
	}
	if closeIdx < 0 {
		return 0, false, false
	}
	inClass := false
	for j := i; j < closeIdx; {
		if j+2 < closeIdx && pat[j+1] == '-' {
			lo, hi := pat[j], pat[j+2]
			if lo > hi {
				return 0, false, false
			}
			if ch >= lo && ch <= hi {
				inClass = true
			}
			j += 3
			continue
		}
		if pat[j] == ch {
			inClass = true
		}
		j++
	}
	if negate {
		inClass = !inClass
	}
	return closeIdx + 1, inClass, true
}

func matchCargoExclude(excludePath, targetRel string) bool {
	ex := cleanCargoRel(excludePath)
	tgt := cleanCargoRel(targetRel)
	if ex == "." {
		return true
	}
	return tgt == ex || strings.HasPrefix(tgt, ex+"/")
}
