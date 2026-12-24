package toolchain

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 查找版本声明的规则（PLAN #12.3）：显式指定 > 根目录 > 子目录中的所有声明。
func TestDeclFinder(t *testing.T) {
	t.Parallel()
	monorepo := map[string]string{
		"app/go.mod":              "module app\n\ngo 1.24.0\n\ntoolchain go1.24.4\n",
		"server/go.mod":           "module server\n\ngo 1.24.4\n",
		"app/ui/package.json":     `{"name":"ui"}`,
		"server/web/package.json": `{"name":"web","engines":{"node":">=22"}}`,
		"app/ui/.node-version":    "22.11.0\n",
	}
	with := func(base map[string]string, extra map[string]string) map[string]string {
		out := maps.Clone(base)
		maps.Copy(out, extra)
		return out
	}
	cases := []struct {
		name  string
		files map[string]string
		rt    string
		want  []string // 候选的 Source
		err   string
	}{
		{
			name:  "单模块仓库：只用根目录的声明，不看子目录",
			files: map[string]string{"go.mod": "module x\ngo 1.24\n", "tools/go.mod": "module tools\ngo 1.23\n"},
			rt:    "go",
			want:  []string{"go.mod go"},
		},
		{
			name:  "monorepo：子目录中的所有 go 声明",
			files: monorepo,
			rt:    "go",
			want:  []string{"app/go.mod toolchain", "server/go.mod go"},
		},
		{
			name:  "monorepo：每个目录按自己的优先级取一个 node 声明",
			files: monorepo,
			rt:    "node",
			want:  []string{"app/ui/.node-version", "server/web/package.json engines.node"},
		},
		{
			name: "跳过隐藏目录、node_modules、vendor、testdata",
			files: with(monorepo, map[string]string{
				".claude/skills/x/go.mod":            "module x\ngo 1.20\n",
				"app/ui/node_modules/a/package.json": `{"engines":{"node":"18"}}`,
				"server/vendor/b/go.mod":             "module b\ngo 1.19\n",
				"server/testdata/go.mod":             "module t\ngo 1.18\n",
			}),
			rt:   "go",
			want: []string{"app/go.mod toolchain", "server/go.mod go"},
		},
		{
			name: "跳过隐藏目录、node_modules、vendor、testdata、target（Rust）",
			files: map[string]string{
				".hidden/Cargo.toml":            "[package]\nrust-version = \"1.70\"\n",
				"node_modules/a/Cargo.toml":     "[package]\nrust-version = \"1.70\"\n",
				"vendor/b/Cargo.toml":           "[package]\nrust-version = \"1.70\"\n",
				"testdata/c/Cargo.toml":         "[package]\nrust-version = \"1.70\"\n",
				"crate/target/debug/Cargo.toml": "[package]\nrust-version = \"1.70\"\n",
				"crate/Cargo.toml":              "[package]\nrust-version = \"1.85\"\n",
			},
			rt:   "rust",
			want: []string{"crate/Cargo.toml package.rust-version"},
		},
		{
			name:  "显式指定文件",
			files: with(monorepo, map[string]string{ConfigPath: "[declarations]\ngo = \"server/go.mod\"\n"}),
			rt:    "go",
			want:  []string{"server/go.mod go"},
		},
		{
			name:  "显式指定目录：按同一目录中的优先级读取",
			files: with(monorepo, map[string]string{ConfigPath: "[declarations]\nnode = \"app/ui\"\n"}),
			rt:    "node",
			want:  []string{"app/ui/.node-version"},
		},
		{
			name:  "显式指定优先于根目录",
			files: map[string]string{"go.mod": "module x\ngo 1.24\n", "tools/go.mod": "module t\ngo 1.23\n", ConfigPath: "[declarations]\ngo = \"tools/go.mod\"\n"},
			rt:    "go",
			want:  []string{"tools/go.mod go"},
		},
		{
			name:  "显式指定根目录的文件",
			files: map[string]string{"go.mod": "module x\ngo 1.24\n", ConfigPath: "[declarations]\ngo = \"go.mod\"\n"},
			rt:    "go",
			want:  []string{"go.mod go"},
		},
		{
			name:  "显式指定的文件中没有该 runtime 的声明",
			files: with(monorepo, map[string]string{ConfigPath: "[declarations]\nnode = \"app/ui/package.json\"\n"}),
			rt:    "node",
			err:   `.kiln/runtimes.toml 的 [declarations] node = "app/ui/package.json"：其中没有 node 的版本声明`,
		},
		{
			name:  "显式指定的路径不存在",
			files: with(monorepo, map[string]string{ConfigPath: "[declarations]\ngo = \"cmd/go.mod\"\n"}),
			rt:    "go",
			err:   `[declarations] go = "cmd/go.mod"：`,
		},
		{
			name:  "显式指定的路径在仓库外",
			files: with(monorepo, map[string]string{ConfigPath: "[declarations]\ngo = \"../go.mod\"\n"}),
			rt:    "go",
			err:   "应为仓库中的相对路径",
		},
		{
			name:  "不是内置 runtime",
			files: with(monorepo, map[string]string{ConfigPath: "[declarations]\nruby = \"app\"\n"}),
			rt:    "go",
			err:   "[declarations] 中的 ruby 不是内置 runtime",
		},
		{
			name:  "不支持的配置",
			files: with(monorepo, map[string]string{ConfigPath: "tla2tools = \"1.8.0\"\n"}),
			rt:    "go",
			err:   `不支持 "tla2tools"`,
		},
		{
			name:  "哪里都没有声明",
			files: map[string]string{"app/main.go": "package main\n"},
			rt:    "go",
			err:   "找不到 runtime go 的版本声明",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := findSources(t, writeRepo(t, tc.files), tc.rt)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("find = %v, %v，期望错误包含 %q", got, err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("find = %q，期望 %q", got, tc.want)
			}
		})
	}
}

// 显式指定的不是版本声明文件时报错。
func TestDeclFinderExplicitNotDeclFile(t *testing.T) {
	t.Parallel()
	repo := writeRepo(t, map[string]string{"app/go.mod": "module x\ngo 1.24\n", "app/README.md": "x", ConfigPath: "[declarations]\ngo = \"app/README.md\"\n"})
	if _, err := findSources(t, repo, "go"); err == nil || !strings.Contains(err.Error(), "不是版本声明文件") {
		t.Fatalf("find = %v，期望不是版本声明文件", err)
	}
}

// git 仓库中只看跟踪的和未被忽略的文件：构建产物、第三方下载中的声明不参与。
func TestDeclFinderGitIgnored(t *testing.T) {
	t.Parallel()
	repo := writeRepo(t, map[string]string{
		".gitignore":                   "build/\n",
		"app/go.mod":                   "module app\ntoolchain go1.24.4\n",
		"app/new/.node-version":        "22\n", // 未跟踪但没有被忽略：参与
		"app/build/third/package.json": `{"engines":{"node":"18"}}`,
		"app/build/third/go.mod":       "module third\ngo 1.20\n",
	})
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init：%v %s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "app/go.mod").CombinedOutput(); err != nil {
		t.Fatalf("git add：%v %s", err, out)
	}
	for rt, want := range map[string][]string{"go": {"app/go.mod toolchain"}, "node": {"app/new/.node-version"}} {
		got, err := findSources(t, repo, rt)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s：find = %q，期望 %q", rt, got, want)
		}
	}

	t.Run("同目录部分文件被忽略时不重读兄弟文件", func(t *testing.T) {
		t.Parallel()
		siblingRepo := writeRepo(t, map[string]string{
			".gitignore":              "app/go.mod\napp/rust-toolchain.toml\n",
			"app/go.mod":              "module app\ngo 1.23\n",
			"server/go.mod":           "module server\ngo 1.24\n",
			"app/Cargo.toml":          "[package]\nname = \"app\"\nrust-version = \"1.85\"\n",
			"app/rust-toolchain.toml": "[toolchain]\nchannel = \"1.84\"\n",
		})
		if out, err := exec.Command("git", "-C", siblingRepo, "init", "-q").CombinedOutput(); err != nil {
			t.Skipf("git init：%v %s", err, out)
		}
		if out, err := exec.Command("git", "-C", siblingRepo, "add", "app/Cargo.toml", "server/go.mod").CombinedOutput(); err != nil {
			t.Fatalf("git add：%v %s", err, out)
		}
		for rt, want := range map[string][]string{
			"go":   {"server/go.mod go"},
			"rust": {"app/Cargo.toml package.rust-version"},
		} {
			got, err := findSources(t, siblingRepo, rt)
			if err != nil {
				t.Fatalf("%s：find = %v", rt, err)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s：find = %q，期望 %q", rt, got, want)
			}
		}
	})
}

func findSources(t *testing.T, repo, rt string) ([]string, error) {
	t.Helper()
	f, err := newDeclFinder(context.Background(), repo)
	if err != nil {
		return nil, err
	}
	cands, err := f.find(rt)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(cands))
	for i, d := range cands {
		out[i] = d.Source
	}
	return out, nil
}

// monorepo：多个声明解析出同一个版本时直接使用；不一致时报歧义并提示怎么显式选择；显式选择后可以生成。
func TestGenerateMonorepo(t *testing.T) {
	f := newFakeUpstream(t)
	rel := registerAll(t, f)
	needs := map[string][]string{"go": {"linux/amd64"}, "node": {"linux/amd64"}}

	t.Run("一致", func(t *testing.T) {
		// 1.24 和 1.24.4 都解析为 1.24.4；node 只有一个声明
		repo := writeRepo(t, map[string]string{
			"app/go.mod":           "module app\n\ngo 1.24\n",
			"server/go.mod":        "module server\n\ngo 1.24.0\n\ntoolchain go1.24.4\n",
			"app/ui/package.json":  `{"name":"ui"}`,
			"app/ui/.node-version": "22.11.0\n",
		})
		var logs []string
		lock, err := Generate(context.Background(), repo, needs, nil, func(format string, args ...any) {
			logs = append(logs, strings.TrimSpace(fmt.Sprintf(format, args...)))
		})
		if err != nil {
			t.Fatal(err)
		}
		assertLock(t, lock, map[string]*LockEntry{
			"go":   {Name: "go", Version: "1.24.4", Platforms: map[string]string{"linux/amd64": rel.goLinux.digest}},
			"node": {Name: "node", Version: "22.11.0", Platforms: map[string]string{"linux/amd64": rel.nodeLinux.digest}},
		})
		want := `go 1.24.4（来自 app/go.mod go "1.24"、server/go.mod toolchain "1.24.4"）`
		if !slices.Contains(logs, want) {
			t.Errorf("进度输出 %q，期望包含 %q", logs, want)
		}
	})

	conflict := map[string]string{
		"app/go.mod":           "module app\ntoolchain go1.24.4\n",
		"server/go.mod":        "module server\ngo 1.24.3\n",
		"app/ui/.node-version": "22.11.0\n",
	}
	t.Run("不一致时报歧义", func(t *testing.T) {
		_, err := Generate(context.Background(), writeRepo(t, conflict), needs, nil, discardf)
		if err == nil {
			t.Fatal("期望报歧义")
		}
		for _, want := range []string{
			"runtime go 的版本声明不一致",
			`app/go.mod toolchain = "1.24.4" → 1.24.4`,
			`server/go.mod go = "1.24.3" → 1.24.3`,
			"[declarations]\n  go = \"app/go.mod\"",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("错误 %q 中没有 %q", err, want)
			}
		}
	})

	t.Run("显式选择", func(t *testing.T) {
		files := map[string]string{ConfigPath: "[declarations]\ngo = \"app/go.mod\"\n"}
		maps.Copy(files, conflict)
		lock, err := Generate(context.Background(), writeRepo(t, files), map[string][]string{"go": {"linux/amd64"}}, nil, discardf)
		if err != nil {
			t.Fatal(err)
		}
		if got := lock.Entries["go"].Version; got != "1.24.4" {
			t.Errorf("go = %s，期望 1.24.4（app/go.mod）", got)
		}
	})

	t.Run("其中一个声明解析失败", func(t *testing.T) {
		repo := writeRepo(t, map[string]string{"app/go.mod": "module app\ngo 1.24\n", "server/go.mod": "module s\ngo 1.21\n"})
		_, err := Generate(context.Background(), repo, map[string][]string{"go": {"linux/amd64"}}, nil, discardf)
		if err == nil || !strings.Contains(err.Error(), `server/go.mod go = "1.21"`) {
			t.Fatalf("Generate = %v，期望指出 server/go.mod", err)
		}
	})
}

func TestDeclFinderRustParseErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		files    map[string]string
		wantErrs []string
	}{
		{
			name: "rust-toolchain.toml 数值 channel 不静默回退 Cargo.toml",
			files: map[string]string{
				"go.mod":              "module demo\ngo 1.24\n",
				"rust-toolchain.toml": "[toolchain]\nchannel = 1.84\n",
				"Cargo.toml":          "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"rust-toolchain.toml", "toolchain.channel"},
		},
		{
			name: "rust-toolchain.toml TOML 语法损坏不静默回退",
			files: map[string]string{
				"rust-toolchain.toml": "[toolchain\nchannel = \"1.84\"\n",
				"Cargo.toml":          "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"rust-toolchain.toml", "toolchain.channel"},
		},
		{
			name: "rust-toolchain.toml 显式空 channel 报错",
			files: map[string]string{
				"rust-toolchain.toml": "[toolchain]\nchannel = \"\"\n",
				"Cargo.toml":          "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"rust-toolchain.toml", "toolchain.channel"},
		},
		{
			name: "rust-toolchain TOML 数值 channel 不静默回退",
			files: map[string]string{
				"rust-toolchain": "[toolchain]\nchannel = 1.84\n",
				"Cargo.toml":     "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"rust-toolchain", "toolchain.channel"},
		},
		{
			name: "rust-toolchain.toml 顶层 channel 报错",
			files: map[string]string{
				"rust-toolchain.toml": "channel = 1.84\n",
				"Cargo.toml":          "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"rust-toolchain.toml", "toolchain.channel"},
		},
		{
			name: "rust-toolchain 顶层 channel 报错",
			files: map[string]string{
				"rust-toolchain": "channel = \"1.84\"\n",
				"Cargo.toml":     "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"rust-toolchain", "toolchain.channel"},
		},
		{
			name: "rust-toolchain 混写纯文本与 TOML 报错",
			files: map[string]string{
				"rust-toolchain": "1.84\n[toolchain]\nchannel = \"1.85\"\n",
				"Cargo.toml":     "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"rust-toolchain", "toolchain.channel"},
		},
		{
			name: "rust-toolchain 多行纯文本声明报错",
			files: map[string]string{
				"rust-toolchain": "1.84\n1.85\n",
				"Cargo.toml":     "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"rust-toolchain", "只能包含一行"},
		},
		{
			name: "Cargo.toml 数值 package.rust-version 报错",
			files: map[string]string{
				"Cargo.toml": "[package]\nname = \"demo\"\nrust-version = 1.85\n",
			},
			wantErrs: []string{"Cargo.toml", "package.rust-version"},
		},
		{
			name: "Cargo.toml 数值 workspace.package.rust-version 报错",
			files: map[string]string{
				"Cargo.toml": "[workspace.package]\nrust-version = 1.85\n",
			},
			wantErrs: []string{"Cargo.toml", "workspace.package.rust-version"},
		},
		{
			name: "子目录中损坏的 rust-toolchain.toml 传播错误",
			files: map[string]string{
				"crate-a/rust-toolchain.toml": "[toolchain]\nchannel = 1.84\n",
				"crate-b/Cargo.toml":          "[package]\nname = \"b\"\nrust-version = \"1.85.1\"\n",
			},
			wantErrs: []string{"crate-a/rust-toolchain.toml", "toolchain.channel"},
		},
		{
			name: "显式指定损坏的 rust-toolchain.toml 传播错误",
			files: map[string]string{
				ConfigPath:                "[declarations]\nrust = \"app/rust-toolchain.toml\"\n",
				"app/rust-toolchain.toml": "[toolchain]\nchannel = 1.84\n",
			},
			wantErrs: []string{"app/rust-toolchain.toml", "toolchain.channel"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := writeRepo(t, tc.files)
			_, err := findSources(t, repo, "rust")
			if err == nil {
				t.Fatalf("find(rust) 期望报错，实际返回 nil")
			}
			for _, want := range tc.wantErrs {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("错误 %q 未包含 %q", err.Error(), want)
				}
			}
			if _, hasGo := tc.files["go.mod"]; hasGo {
				got, goErr := findSources(t, repo, "go")
				if goErr != nil || !slices.Equal(got, []string{"go.mod go"}) {
					t.Errorf("损坏的 rust-toolchain.toml 不应影响 go 查找：%v, %v", got, goErr)
				}
			}
		})
	}
}

func TestDeclFinderRustUnreadableFiles(t *testing.T) {
	t.Parallel()

	t.Run("rust-toolchain.toml 无读权限时报错而不回退 Cargo.toml", func(t *testing.T) {
		t.Parallel()
		repo := writeRepo(t, map[string]string{
			"go.mod":              "module demo\ngo 1.24\n",
			"rust-toolchain.toml": "[toolchain]\nchannel = \"nightly\"\n",
			"Cargo.toml":          "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
		})
		p := filepath.Join(repo, "rust-toolchain.toml")
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
		if _, err := os.ReadFile(p); err == nil {
			t.Skip("当前用户可读取 000 权限文件")
		}
		if _, err := findSources(t, repo, "rust"); err == nil || !strings.Contains(err.Error(), "读取 rust-toolchain.toml") {
			t.Fatalf("不可读 rust-toolchain.toml 应报读取错误，实际：%v", err)
		}
		got, err := findSources(t, repo, "go")
		if err != nil || !slices.Equal(got, []string{"go.mod go"}) {
			t.Errorf("不可读 rust-toolchain.toml 不应影响 go 查找：%v, %v", got, err)
		}
	})

	t.Run("rust-toolchain.toml 为目录时报错而不回退 Cargo.toml", func(t *testing.T) {
		t.Parallel()
		repo := writeRepo(t, map[string]string{
			"go.mod":     "module demo\ngo 1.24\n",
			"Cargo.toml": "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
		})
		if err := os.Mkdir(filepath.Join(repo, "rust-toolchain.toml"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := findSources(t, repo, "rust"); err == nil || !strings.Contains(err.Error(), "读取 rust-toolchain.toml") {
			t.Fatalf("目录型 rust-toolchain.toml 应报读取错误，实际：%v", err)
		}
		got, err := findSources(t, repo, "go")
		if err != nil || !slices.Equal(got, []string{"go.mod go"}) {
			t.Errorf("目录型 rust-toolchain.toml 不应影响 go 查找：%v, %v", got, err)
		}
	})

	t.Run("断链软链接 rust-toolchain 报错而不回退 Cargo.toml", func(t *testing.T) {
		t.Parallel()
		repo := writeRepo(t, map[string]string{
			"Cargo.toml": "[package]\nname = \"demo\"\nrust-version = \"1.85.1\"\n",
		})
		if err := os.Symlink("missing-toolchain.toml", filepath.Join(repo, "rust-toolchain")); err != nil {
			t.Fatal(err)
		}
		if _, err := findSources(t, repo, "rust"); err == nil || !strings.Contains(err.Error(), "读取 rust-toolchain") {
			t.Fatalf("断链 rust-toolchain 应报读取错误，实际：%v", err)
		}
	})
}

func findRustDecls(t *testing.T, files map[string]string) ([]declared, error) {
	t.Helper()
	f, err := newDeclFinder(context.Background(), writeRepo(t, files))
	if err != nil {
		return nil, err
	}
	return f.find("rust")
}

func TestDeclFinderCargoWorkspaceInheritance(t *testing.T) {
	t.Parallel()

	t.Run("显式指定成员文件或目录继承根工作区版本", func(t *testing.T) {
		t.Parallel()
		base := map[string]string{
			"Cargo.toml":             "[workspace]\nmembers = [\"crates/demo\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
		}
		for _, target := range []string{"crates/demo/Cargo.toml", "crates/demo"} {
			files := maps.Clone(base)
			files[ConfigPath] = fmt.Sprintf("[declarations]\nrust = %q\n", target)
			got, err := findRustDecls(t, files)
			if err != nil {
				t.Fatalf("rust=%q：find = %v", target, err)
			}
			if len(got) != 1 || got[0].Spec != "1.85.1" || got[0].Source != "Cargo.toml workspace.package.rust-version" {
				t.Errorf("rust=%q：got = %+v，期望 1.85.1（Cargo.toml workspace.package.rust-version）", target, got)
			}
		}
	})

	t.Run("多工作区 glob 与 package.workspace 显式继承", func(t *testing.T) {
		t.Parallel()
		base := map[string]string{
			"ws-a/Cargo.toml":                 "[workspace]\nmembers = [\"crates/*\"]\n[workspace.package]\nrust-version = \"1.84.0\"\n",
			"ws-a/crates/demo/Cargo.toml":     "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
			"ws-b/Cargo.toml":                 "[workspace]\nmembers = [\"crates/**\", \"../ext/app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			"ws-b/crates/sub/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
			"ext/app/Cargo.toml":              "[package]\nname = \"app\"\nworkspace = \"../../ws-b\"\nrust-version.workspace = true\n",
		}
		for _, tc := range []struct {
			target, wantSpec, wantSrc string
		}{
			{"ws-a/crates/demo", "1.84.0", "ws-a/Cargo.toml workspace.package.rust-version"},
			{"ws-b/crates/sub/demo/Cargo.toml", "1.85.1", "ws-b/Cargo.toml workspace.package.rust-version"},
			{"ext/app/Cargo.toml", "1.85.1", "ws-b/Cargo.toml workspace.package.rust-version"},
		} {
			files := maps.Clone(base)
			files[ConfigPath] = fmt.Sprintf("[declarations]\nrust = %q\n", tc.target)
			got, err := findRustDecls(t, files)
			if err != nil {
				t.Fatalf("rust=%q：find = %v", tc.target, err)
			}
			if len(got) != 1 || got[0].Spec != tc.wantSpec || got[0].Source != tc.wantSrc {
				t.Errorf("rust=%q：got = %+v，期望 %s (%s)", tc.target, got, tc.wantSpec, tc.wantSrc)
			}
		}
	})

	t.Run("成员目录 rust-toolchain.toml 优先且子目录工作区自动扫描不重复", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"ws/Cargo.toml":                      "[workspace]\nmembers = [\"crates/*\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			"ws/crates/demo/Cargo.toml":          "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
			"ws/crates/demo/rust-toolchain.toml": "[toolchain]\nchannel = \"1.86.0\"\n",
			ConfigPath:                           "[declarations]\nrust = \"ws/crates/demo\"\n",
		}
		got, err := findRustDecls(t, files)
		if err != nil || len(got) != 1 || got[0].Spec != "1.86.0" {
			t.Fatalf("目录显式声明应优先 rust-toolchain.toml：%v, %v", got, err)
		}

		autoFiles := map[string]string{
			"ws/Cargo.toml":             "[workspace]\nmembers = [\"crates/*\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			"ws/crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
		}
		gotAuto, err := findRustDecls(t, autoFiles)
		if err != nil || len(gotAuto) != 1 || gotAuto[0].Spec != "1.85.1" || gotAuto[0].Source != "ws/Cargo.toml workspace.package.rust-version" {
			t.Fatalf("子目录工作区自动扫描应去重：%v, %v", gotAuto, err)
		}
	})

	t.Run("路径依赖成员与精确成员覆盖父目录 exclude", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			files map[string]string
		}{
			{
				name: "经成员路径依赖加入工作区",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"app/Cargo.toml":         "[package]\nname = \"app\"\n[dependencies]\ndemo = { path = \"../crates/demo\" }\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
			},
			{
				name: "经 workspace.dependencies 继承路径依赖加入工作区",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n[workspace.dependencies]\ndemo = { path = \"crates/demo\" }\n",
					"app/Cargo.toml":         "[package]\nname = \"app\"\n[dependencies]\ndemo.workspace = true\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
			},
			{
				name: "精确 members 项优先于父目录 exclude",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"crates/demo\"]\nexclude = [\"crates\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
			},
			{
				name: "根 package 路径依赖且省略 members 时加入工作区",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[package]\nname = \"root\"\n[dependencies]\ndemo = { path = \"crates/demo\" }\n[workspace]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, err := findRustDecls(t, tc.files)
				if err != nil || len(got) != 1 || got[0].Spec != "1.85.1" {
					t.Fatalf("find = %+v, %v，期望 1.85.1", got, err)
				}
			})
		}
	})
}

func TestDeclFinderCargoWorkspaceErrorsAndGitIgnore(t *testing.T) {
	t.Parallel()

	t.Run("非法工作区继承边界均明确报错", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			files map[string]string
			want  string
		}{
			{
				name: "成员被 workspace.exclude 排除",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"crates/*\"]\nexclude = [\"crates/demo\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
				want: "未找到所属工作区的 workspace.package.rust-version",
			},
			{
				name: "成员不在 workspace.members 列表内",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"crates/other\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
				want: "crates/demo 不是 Cargo.toml 工作区的成员",
			},
			{
				name: "省略 members 且无路径依赖时拒绝",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
				want: "crates/demo 不是 Cargo.toml 工作区的成员",
			},
			{
				name: "空 members 且无路径依赖时拒绝",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = []\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
				want: "crates/demo 不是 Cargo.toml 工作区的成员",
			},
			{
				name: "显式 package.workspace 不能绕过 exclude",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"crates/*\"]\nexclude = [\"crates/demo\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nworkspace = \"../..\"\nrust-version.workspace = true\n",
				},
				want: "crates/demo 不是 Cargo.toml 工作区的成员",
			},
			{
				name: "显式 package.workspace 不能授予非成员资格",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
					"app/Cargo.toml":         "[package]\nname = \"app\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nworkspace = \"../..\"\nrust-version.workspace = true\n",
				},
				want: "crates/demo 不是 Cargo.toml 工作区的成员",
			},
			{
				name: "工作区未定义 workspace.package.rust-version",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"crates/demo\"]\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				},
				want: "Cargo.toml：未定义 workspace.package.rust-version",
			},
			{
				name: "package.workspace 越出仓库根目录",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nworkspace = \"../../../outside\"\nrust-version.workspace = true\n",
				},
				want: "超出仓库根目录",
			},
			{
				name: "自工作区缺少 workspace.package.rust-version 不向外层工作区回退",
				files: map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             "[workspace]\nmembers = [\"crates/demo\"]\n[workspace.package]\nrust-version = \"1.84.0\"\n",
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n[workspace]\nmembers = [\"sub\"]\n",
				},
				want: "crates/demo/Cargo.toml：定义了 [workspace]",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if got, err := findRustDecls(t, tc.files); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got=%v err=%v，期望错误包含 %q", got, err, tc.want)
				}
			})
		}
	})

	t.Run("中间层父 Cargo.toml 断链时报错而不静默跳过", func(t *testing.T) {
		t.Parallel()
		repo := writeRepo(t, map[string]string{
			ConfigPath:                  "[declarations]\nrust = \"ws/crates/demo\"\n",
			"Cargo.toml":                "[workspace]\nmembers = [\"ws/crates/demo\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			"ws/crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
		})
		if err := os.Symlink("missing.toml", filepath.Join(repo, "ws/Cargo.toml")); err != nil {
			t.Fatal(err)
		}
		if _, err := findSources(t, repo, "rust"); err == nil || !strings.Contains(err.Error(), "读取 ws/Cargo.toml") {
			t.Fatalf("中间层断链 Cargo.toml 应报读取错误，实际：%v", err)
		}
	})

	t.Run("自动扫描不读取被 Git 忽略的工作区 Cargo.toml", func(t *testing.T) {
		t.Parallel()
		initGit := func(t *testing.T, repo string) {
			t.Helper()
			if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
				t.Skipf("git init：%v %s", err, out)
			}
			if out, err := exec.Command("git", "-C", repo, "add", ".").CombinedOutput(); err != nil {
				t.Fatalf("git add：%v %s", err, out)
			}
		}

		// 有外层可见工作区时，忽略的中间工作区不产生冲突，结果与删除忽略文件一致
		baseFiles := map[string]string{
			".gitignore":                      "group/ws/Cargo.toml\n",
			"group/Cargo.toml":                "[workspace]\nmembers = [\"ws/crates/demo\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			"group/ws/crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
		}
		withIgnored := maps.Clone(baseFiles)
		withIgnored["group/ws/Cargo.toml"] = "[workspace]\nmembers = [\"crates/*\"]\n[workspace.package]\nrust-version = \"1.84.0\"\n"

		repoWith := writeRepo(t, withIgnored)
		initGit(t, repoWith)
		repoClean := writeRepo(t, baseFiles)
		initGit(t, repoClean)

		fWith, err := newDeclFinder(context.Background(), repoWith)
		if err != nil {
			t.Fatal(err)
		}
		gotWith, err := fWith.find("rust")
		if err != nil {
			t.Fatalf("含忽略工作区清单时 find = %v", err)
		}
		fClean, err := newDeclFinder(context.Background(), repoClean)
		if err != nil {
			t.Fatal(err)
		}
		gotClean, err := fClean.find("rust")
		if err != nil {
			t.Fatalf("无忽略工作区清单时 find = %v", err)
		}
		if !slices.Equal(gotWith, gotClean) || len(gotWith) != 1 || gotWith[0].Spec != "1.85.1" {
			t.Errorf("结果不一致：with=%+v clean=%+v", gotWith, gotClean)
		}

		// 仅有被忽略的工作区（无外层工作区），隐式上溯与 package.workspace 均不可读取它
		for _, memberTOML := range []string{
			"[package]\nname = \"demo\"\nrust-version.workspace = true\n",
			"[package]\nname = \"demo\"\nworkspace = \"../..\"\nrust-version.workspace = true\n",
		} {
			repo := writeRepo(t, map[string]string{
				".gitignore":                "ws/Cargo.toml\n",
				"ws/Cargo.toml":             "[workspace]\nmembers = [\"crates/*\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
				"ws/crates/demo/Cargo.toml": memberTOML,
			})
			initGit(t, repo)
			if got, err := findSources(t, repo, "rust"); err == nil {
				t.Fatalf("不应读取被 Git 忽略的 ws/Cargo.toml，实际返回 %v", got)
			}
		}
	})
}

func TestDeclFinderCargoWorkspaceGlobAndLegacyDeps(t *testing.T) {
	t.Parallel()

	t.Run("显式 glob 仅访问匹配前缀不受无关不可读目录影响且支持隐藏成员目录", func(t *testing.T) {
		t.Parallel()
		repo := writeRepo(t, map[string]string{
			ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
			"Cargo.toml":             "[workspace]\nmembers = [\"apps/*\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			"apps/app/Cargo.toml":    "[package]\nname = \"app\"\n[dependencies]\ndemo = { path = \"../../crates/demo\" }\n",
			"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
		})
		otherDir := filepath.Join(repo, "other")
		if err := os.Mkdir(otherDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(otherDir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(otherDir, 0o755) })
		got, err := findSources(t, repo, "rust")
		if err != nil || !slices.Equal(got, []string{"Cargo.toml workspace.package.rust-version"}) {
			t.Fatalf("无关不可读目录不应阻断显式 glob 成员解析：%v, %v", got, err)
		}

		hiddenFiles := map[string]string{
			ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
			"Cargo.toml":             "[workspace]\nmembers = [\".ap*\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			".app/Cargo.toml":        "[package]\nname = \"app\"\n[dependencies]\ndemo = { path = \"../crates/demo\" }\n",
			"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
		}
		gotHidden, err := findRustDecls(t, hiddenFiles)
		if err != nil || len(gotHidden) != 1 || gotHidden[0].Spec != "1.85.1" {
			t.Fatalf("显式 glob .ap* 应匹配 .app 成员：%v, %v", gotHidden, err)
		}
	})

	t.Run("exclude 按字面路径且 members 支持 Cargo 否定字符类 [!a]", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			wsTOML  string
			wantErr bool
		}{
			{
				name:   "exclude 中的通配符不展开",
				wsTOML: "[workspace]\nmembers = [\"crates/*\"]\nexclude = [\"crates/d*\", \"crates/*\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			},
			{
				name:   "members 支持 [!a] 否定字符类",
				wsTOML: "[workspace]\nmembers = [\"crates/[!a]emo\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
			},
			{
				name:    "members 不把 [^a] 当作否定字符类",
				wsTOML:  "[workspace]\nmembers = [\"crates/[^a]emo\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
				wantErr: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, err := findRustDecls(t, map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             tc.wsTOML,
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				})
				if tc.wantErr {
					if err == nil {
						t.Fatalf("期望报错，实际返回 %+v", got)
					}
					return
				}
				if err != nil || len(got) != 1 || got[0].Spec != "1.85.1" {
					t.Fatalf("got=%+v err=%v，期望 1.85.1", got, err)
				}
			})
		}
	})

	t.Run("Edition 2021 支持下划线依赖表且规范表优先、2024 拒绝下划线表", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			wsTOML  string
			appTOML string
			wantErr bool
		}{
			{
				name:    "2021 dev_dependencies",
				wsTOML:  "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
				appTOML: "[package]\nname = \"app\"\nedition = \"2021\"\n[dev_dependencies]\ndemo = { path = \"../crates/demo\" }\n",
			},
			{
				name:    "2021 build_dependencies",
				wsTOML:  "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
				appTOML: "[package]\nname = \"app\"\nedition = \"2021\"\n[build_dependencies]\ndemo = { path = \"../crates/demo\" }\n",
			},
			{
				name:    "2021 target dev_dependencies",
				wsTOML:  "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
				appTOML: "[package]\nname = \"app\"\nedition = \"2021\"\n[target.\"cfg(unix)\".dev_dependencies]\ndemo = { path = \"../crates/demo\" }\n",
			},
			{
				name:    "2021 同名规范表 dev-dependencies 优先于 dev_dependencies",
				wsTOML:  "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
				appTOML: "[package]\nname = \"app\"\nedition = \"2021\"\n[dev-dependencies]\n[dev_dependencies]\ndemo = { path = \"../crates/demo\" }\n",
				wantErr: true,
			},
			{
				name:    "2024 拒绝 dev_dependencies",
				wsTOML:  "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nrust-version = \"1.85.1\"\n",
				appTOML: "[package]\nname = \"app\"\nedition = \"2024\"\n[dev_dependencies]\ndemo = { path = \"../crates/demo\" }\n",
				wantErr: true,
			},
			{
				name:    "2024 经 workspace.package.edition 继承同样拒绝 dev_dependencies",
				wsTOML:  "[workspace]\nmembers = [\"app\"]\n[workspace.package]\nedition = \"2024\"\nrust-version = \"1.85.1\"\n",
				appTOML: "[package]\nname = \"app\"\nedition.workspace = true\n[dev_dependencies]\ndemo = { path = \"../crates/demo\" }\n",
				wantErr: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, err := findRustDecls(t, map[string]string{
					ConfigPath:               "[declarations]\nrust = \"crates/demo/Cargo.toml\"\n",
					"Cargo.toml":             tc.wsTOML,
					"app/Cargo.toml":         tc.appTOML,
					"crates/demo/Cargo.toml": "[package]\nname = \"demo\"\nrust-version.workspace = true\n",
				})
				if tc.wantErr {
					if err == nil {
						t.Fatalf("期望报错，实际返回 %+v", got)
					}
					return
				}
				if err != nil || len(got) != 1 || got[0].Spec != "1.85.1" {
					t.Fatalf("got=%+v err=%v，期望 1.85.1", got, err)
				}
			})
		}
	})
}
