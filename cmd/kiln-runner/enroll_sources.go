package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hewenyu/kilnflow.dev/internal/redact"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
)

const clearSourceToken = "-"

type enrollSourceFlags struct {
	interactive     bool
	defaultSource   string
	goSource        string
	nodeSource      string
	pnpmSource      string
	bunSource       string
	cmakeSource     string
	ninjaSource     string
	sccacheSource   string
	runtimeFallback bool
}

func bindEnrollSourceFlags(fs *flag.FlagSet) *enrollSourceFlags {
	f := &enrollSourceFlags{}
	fs.BoolVar(&f.interactive, "interactive", false, "交互式配置本机 runtime 下载源")
	fs.StringVar(&f.defaultSource, "runtime-source", "", "本机默认 runtime 下载源：official 或通用下载代理前缀 URL（- 清除）")
	fs.StringVar(&f.goSource, "go-source", "", "Go 下载源地址，official 切回官方源，- 清除单项设置")
	fs.StringVar(&f.nodeSource, "node-source", "", "Node.js 下载源地址，official 切回官方源，- 清除单项设置")
	fs.StringVar(&f.pnpmSource, "pnpm-source", "", "pnpm 的 npm registry 地址，official 切回官方源，- 清除单项设置")
	fs.StringVar(&f.bunSource, "bun-source", "", "Bun 下载源地址，official 切回官方源，- 清除单项设置")
	fs.StringVar(&f.cmakeSource, "cmake-source", "", "CMake 下载源地址，official 切回官方源，- 清除单项设置")
	fs.StringVar(&f.ninjaSource, "ninja-source", "", "Ninja 下载源地址，official 切回官方源，- 清除单项设置")
	fs.StringVar(&f.sccacheSource, "sccache-source", "", "sccache 下载源地址，official 切回官方源，- 清除单项设置")
	fs.BoolVar(&f.runtimeFallback, "runtime-fallback", false, "镜像或代理请求失败时回退官方源（SHA-256 校验失败不回退）")
	return f
}

func (f *enrollSourceFlags) applyVisited(fs *flag.FlagSet, dst *toolchain.Sources) error {
	var flagErr error
	setFlag := func(flagName, raw string, target *string) {
		if flagErr != nil {
			return
		}
		v := strings.TrimSpace(raw)
		if v == "" {
			flagErr = usageErrorf("--%s 不能为空（使用 official 切回官方源，或用 - 清除设置）", flagName)
			return
		}
		if v == clearSourceToken {
			*target = ""
			return
		}
		*target = v
	}
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "runtime-source":
			setFlag(fl.Name, f.defaultSource, &dst.Default)
		case "go-source":
			setFlag(fl.Name, f.goSource, &dst.Go)
		case "node-source":
			setFlag(fl.Name, f.nodeSource, &dst.Node)
		case "pnpm-source":
			setFlag(fl.Name, f.pnpmSource, &dst.Pnpm)
		case "bun-source":
			setFlag(fl.Name, f.bunSource, &dst.Bun)
		case "cmake-source":
			setFlag(fl.Name, f.cmakeSource, &dst.CMake)
		case "ninja-source":
			setFlag(fl.Name, f.ninjaSource, &dst.Ninja)
		case "sccache-source":
			setFlag(fl.Name, f.sccacheSource, &dst.Sccache)
		case "runtime-fallback":
			dst.FallbackToOfficial = f.runtimeFallback
		}
	})
	return flagErr
}

func parseInteractiveValue(raw string) string {
	v := strings.TrimSpace(raw)
	if v == clearSourceToken {
		return ""
	}
	return v
}

func promptRuntimeSources(in io.Reader, out io.Writer, dst *toolchain.Sources) error {
	reader := bufio.NewReader(in)
	fmt.Fprintln(out, "配置本机 runtime 下载源（直接回车保持当前设置，输入 official 使用官方源，输入 - 清除单项设置）：")

	curDefault := "official"
	if v := strings.TrimSpace(dst.Default); v != "" && v != toolchain.SourceOfficial {
		curDefault = redact.URL(v)
	}
	line, err := promptLine(reader, out, fmt.Sprintf("  机器默认源 [%s]（official 或通用下载代理前缀 URL）：", curDefault))
	if err != nil {
		return err
	}
	if line != "" {
		dst.Default = parseInteractiveValue(line)
	}
	if err := (toolchain.Sources{Default: dst.Default}).Validate(); err != nil {
		return err
	}

	items := []struct {
		tool  string
		label string
		field *string
	}{
		{"go", "Go 源", &dst.Go},
		{"node", "Node.js 源", &dst.Node},
		{"pnpm", "pnpm 源（npm registry）", &dst.Pnpm},
		{"bun", "Bun 源", &dst.Bun},
		{"cmake", "CMake 源", &dst.CMake},
		{"ninja", "Ninja 源", &dst.Ninja},
		{"sccache", "sccache 源", &dst.Sccache},
	}
	for _, item := range items {
		hint := formatInteractiveHint(dst, item.tool, *item.field)
		ans, err := promptLine(reader, out, fmt.Sprintf("  %s [%s]：", item.label, hint))
		if err != nil {
			return err
		}
		if ans != "" {
			*item.field = parseInteractiveValue(ans)
		}
		if err := dst.Validate(); err != nil {
			return err
		}
	}

	fbDefault := "否"
	if dst.FallbackToOfficial {
		fbDefault = "是"
	}
	fbAns, err := promptLine(reader, out, fmt.Sprintf("  镜像不可用时回退官方源？(y/n) [%s]：", fbDefault))
	if err != nil {
		return err
	}
	if fbAns != "" {
		switch strings.ToLower(fbAns) {
		case "y", "yes", "true", "1", "是":
			dst.FallbackToOfficial = true
		case "n", "no", "false", "0", "否":
			dst.FallbackToOfficial = false
		default:
			return fmt.Errorf("回退官方源选项无效：%q（请输入 y 或 n）", fbAns)
		}
	}
	return nil
}

func formatInteractiveHint(s *toolchain.Sources, tool, rawField string) string {
	v := strings.TrimSpace(rawField)
	if v == toolchain.SourceOfficial {
		return "official → " + toolchain.OfficialSourceURL(tool)
	}
	if v != "" {
		return redact.URL(v)
	}
	inherited := (toolchain.Sources{Default: s.Default}).Resolve(tool)
	return "跟随默认 → " + inherited.Redacted
}

func promptLine(r *bufio.Reader, out io.Writer, prompt string) (string, error) {
	if _, err := fmt.Fprint(out, prompt); err != nil {
		return "", err
	}
	raw, err := r.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && raw != "" {
			return strings.TrimSpace(raw), nil
		}
		if errors.Is(err, io.EOF) {
			return "", errors.New("交互输入已中断（EOF），未注册")
		}
		return "", fmt.Errorf("读取交互输入：%w", err)
	}
	return strings.TrimSpace(raw), nil
}
