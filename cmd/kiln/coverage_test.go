package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type cliManifest struct {
	Version    int `json:"version"`
	Operations []struct {
		ID            string   `json:"id"`
		CLI           []string `json:"cli"`
		CLIHelpTokens []string `json:"cli_help_tokens"`
	} `json:"operations"`
}

func loadCLIManifest(t *testing.T) *cliManifest {
	t.Helper()
	p := filepath.Join("..", "..", "internal", "archtest", "admin_coverage_manifest.json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读取覆盖清单 %s：%v", p, err)
	}
	var m cliManifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("解析覆盖清单：%v", err)
	}
	return &m
}

func collectCLIHelpText(t *testing.T, cfg string) map[string]string {
	t.Helper()
	out := map[string]string{}
	top := runApp(t, cfg, "", "--help")
	if top.code != exitOK {
		t.Fatalf("kiln --help 失败：code=%d stderr=%q", top.code, top.stderr)
	}
	out[""] = top.stdout
	for _, sub := range [][]string{
		{"admin", "--help"},
		{"cloud", "--help"},
		{"cloud", "provider", "--help"},
		{"cloud", "oidc", "--help"},
		{"cloud", "gcp", "--help"},
		{"cloud", "template", "--help"},
		{"cloud", "instance", "--help"},
		{"cloud", "disk", "--help"},
		{"docker", "--help"},
		{"dispatch", "--help"},
		{"job", "--help"},
		{"merge-queue", "--help"},
		{"runner", "--help"},
		{"scope", "--help"},
	} {
		r := runApp(t, cfg, "", sub...)
		if r.code != exitOK {
			t.Fatalf("kiln %s 失败：code=%d stderr=%q", strings.Join(sub, " "), r.code, r.stderr)
		}
		key := strings.Join(sub[:len(sub)-1], " ")
		out[key] = r.stdout
	}
	return out
}

func checkHelpTokenVisible(helpTexts map[string]string, cliPaths, tokens []string) []string {
	var missing []string
	for _, tok := range tokens {
		found := strings.Contains(helpTexts[""], tok)
		if !found {
			for _, p := range cliPaths {
				parts := strings.Fields(p)
				for n := len(parts); n >= 1 && !found; n-- {
					if txt, ok := helpTexts[strings.Join(parts[:n], " ")]; ok && strings.Contains(txt, tok) {
						found = true
					}
				}
				if found {
					break
				}
			}
		}
		if !found {
			missing = append(missing, tok)
		}
	}
	return missing
}

func isUnknownCommandErr(stderr string) bool {
	return strings.Contains(stderr, "未知的") && (strings.Contains(stderr, "命令") || strings.Contains(stderr, "子命令"))
}

// TestCLICoverage 验证 admin_coverage_manifest.json 中的每一条 CLI 命令在分发器中真实可达，
// 且所有 cli_help_tokens 在顶层或对应子命令 --help 输出中可见。
func TestCLICoverage(t *testing.T) {
	cfg := isolate(t)
	m := loadCLIManifest(t)
	if len(m.Operations) == 0 {
		t.Fatal("覆盖清单 operations 为空")
	}

	a := newApp(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	cmds := a.commands()
	helpTexts := collectCLIHelpText(t, cfg)

	for _, op := range m.Operations {
		for _, cliPath := range op.CLI {
			parts := strings.Fields(cliPath)
			if len(parts) == 0 {
				t.Errorf("operation %s 含空 cli 路径", op.ID)
				continue
			}
			if _, ok := cmds[parts[0]]; !ok {
				t.Errorf("operation %s 的顶层命令 %q 不在 app.commands() 中", op.ID, parts[0])
				continue
			}
			// 1. 直接执行命令路径（未登录环境）：绝不能落入未知命令/未知子命令
			res := runApp(t, cfg, "", parts...)
			if isUnknownCommandErr(res.stderr) {
				t.Errorf("operation %s 命令 %q 不可达：stderr=%q", op.ID, cliPath, res.stderr)
			}
			// 2. 携带 --help 执行（验证分发路径在 flag 解析层面同样可达且不报未知命令）
			helpArgs := append(append([]string{}, parts...), "--help")
			hres := runApp(t, cfg, "", helpArgs...)
			if isUnknownCommandErr(hres.stderr) {
				t.Errorf("operation %s 命令 %q --help 不可达：stderr=%q", op.ID, cliPath, hres.stderr)
			}
		}
		for _, tok := range checkHelpTokenVisible(helpTexts, op.CLI, op.CLIHelpTokens) {
			t.Errorf("operation %s 的帮助片段 %q 未出现在 kiln --help 或子命令 --help 中", op.ID, tok)
		}
	}
}

// TestCLICoverageDetectsMissingHelpToken 负向单测：当帮助文本遗漏命令（如 merge-queue resolve-issues）时必须报错。
func TestCLICoverageDetectsMissingHelpToken(t *testing.T) {
	t.Parallel()
	helpTexts := map[string]string{
		"": "用法：kiln <命令>\n  merge-queue list [REPO]\n",
	}
	missing := checkHelpTokenVisible(helpTexts, []string{"merge-queue resolve-issues"}, []string{"merge-queue resolve-issues REPO PR [--dismiss]"})
	if len(missing) != 1 || missing[0] != "merge-queue resolve-issues REPO PR [--dismiss]" {
		t.Fatalf("应检出缺失的帮助片段，实际 missing = %v", missing)
	}
}

// TestCLICoverageDetectsUnknownSubcommand 负向单测：未知命令或子命令会被分发器拒绝。
func TestCLICoverageDetectsUnknownSubcommand(t *testing.T) {
	cfg := isolate(t)
	for _, args := range [][]string{
		{"nonexistent-cmd"},
		{"docker", "nonexistent"},
		{"merge-queue", "nonexistent"},
		{"admin", "nonexistent"},
		{"cloud", "provider", "nonexistent"},
		{"cloud", "oidc", "nonexistent"},
		{"cloud", "gcp", "nonexistent"},
		{"cloud", "disk", "nonexistent"},
		{"npm", "nonexistent"},
		{"autotag", "nonexistent"},
		{"secret", "nonexistent"},
		{"var", "nonexistent"},
		{"env", "nonexistent"},
		{"cache", "nonexistent"},
	} {
		res := runApp(t, cfg, "", args...)
		if !isUnknownCommandErr(res.stderr) {
			t.Errorf("命令 %v 应报未知命令/子命令，实际 code=%d stderr=%q", args, res.code, res.stderr)
		}
	}
}
