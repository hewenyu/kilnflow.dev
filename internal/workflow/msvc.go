package workflow

import (
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hewenyu/kilnflow.dev/internal/expr"
)

// MSVCConfig 是解析态的 job msvc 配置；支持布尔、架构简写、表达式或映射写法。
type MSVCConfig struct {
	Scalar  string
	Enabled string
	Arch    string
	SDK     string
	Toolset string
	Spectre string
	Pos     Pos
}

// MSVC 是展开后的 Windows MSVC 开发环境配置，保存在 jobs.spec 中。
type MSVC struct {
	Arch    string `json:"arch"`
	SDK     string `json:"sdk,omitempty"`
	Toolset string `json:"toolset,omitempty"`
	Spectre bool   `json:"spectre,omitempty"`
}

var (
	msvcSDKRe     = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}$`)
	msvcToolsetRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}$`)
)

func (d *decoder) parseMSVC(v *yaml.Node) *MSVCConfig {
	v = resolve(v)
	if isNull(v) {
		return nil
	}
	cfg := &MSVCConfig{Pos: pos(v)}
	if v.Kind == yaml.ScalarNode {
		cfg.Scalar = d.str(v)
		return cfg
	}
	d.fields(v, "msvc", handlers{
		"enabled": func(_, v *yaml.Node) { cfg.Enabled = d.str(v) },
		"arch":    func(_, v *yaml.Node) { cfg.Arch = d.str(v) },
		"sdk":     func(_, v *yaml.Node) { cfg.SDK = d.str(v) },
		"toolset": func(_, v *yaml.Node) { cfg.Toolset = d.str(v) },
		"spectre": func(_, v *yaml.Node) { cfg.Spectre = d.str(v) },
	}, nil)
	return cfg
}

func (c *MSVCConfig) staticDisabled() bool {
	if c == nil {
		return true
	}
	if c.Scalar != "" && !expr.HasExpr(c.Scalar) {
		s := strings.ToLower(strings.TrimSpace(c.Scalar))
		return s == "false" || s == ""
	}
	if c.Enabled != "" && !expr.HasExpr(c.Enabled) {
		return strings.EqualFold(strings.TrimSpace(c.Enabled), "false")
	}
	return false
}

func (c *MSVCConfig) staticEnabled() bool {
	if c == nil || c.staticDisabled() {
		return false
	}
	if c.Scalar != "" {
		return !expr.HasExpr(c.Scalar)
	}
	if c.Enabled != "" {
		return !expr.HasExpr(c.Enabled)
	}
	return true
}

func (d *decoder) checkMSVC(j *Job) {
	m := j.MSVC
	if m == nil {
		return
	}
	if j.Release != nil || j.Image != nil {
		d.errJob(j, m.Pos, "job %s：msvc 只能用于在 Runner 上执行 steps 的 job", j.ID)
	}
	if m.staticEnabled() && (j.Container != "" || j.VM != "") {
		d.errJob(j, m.Pos, "job %s：msvc 只能用于在 Windows 宿主机上执行的 job，不能与 container、vm 同时使用", j.ID)
	}
	d.noSecrets(j, "msvc", m.Scalar)
	d.noSecrets(j, "msvc.enabled", m.Enabled)
	d.noSecrets(j, "msvc.arch", m.Arch)
	d.noSecrets(j, "msvc.sdk", m.SDK)
	d.noSecrets(j, "msvc.toolset", m.Toolset)
	d.noSecrets(j, "msvc.spectre", m.Spectre)
}

func normalizeMSVCArch(raw, platform string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		switch platform {
		case "windows/amd64":
			return "x64", nil
		case "windows/arm64":
			return "arm64", nil
		default:
			return "", fmt.Errorf("msvc 无法为平台 %q 推导目标架构", platform)
		}
	}
	switch s {
	case "amd64", "x64":
		return "x64", nil
	case "arm64":
		return "arm64", nil
	case "x86":
		return "x86", nil
	default:
		return "", fmt.Errorf("msvc.arch %q 无效（只支持 x64、arm64、x86）", raw)
	}
}

func expandMSVC(spec *Spec, j *Job, cx jobContexts, in *interpolator) {
	m := j.MSVC
	if m == nil {
		return
	}
	var archRaw, sdk, toolset string
	var spectre bool

	if m.Scalar != "" {
		val := strings.TrimSpace(in.str("msvc", m.Scalar, cx.run))
		switch strings.ToLower(val) {
		case "", "false":
			return
		case "true":
		default:
			archRaw = val
		}
	} else {
		if m.Enabled != "" {
			en := strings.ToLower(strings.TrimSpace(in.str("msvc.enabled", m.Enabled, cx.run)))
			switch en {
			case "", "false":
				return
			case "true":
			default:
				in.fail(fmt.Errorf("msvc.enabled %q 无效（只能是 true 或 false）", en))
				return
			}
		}
		archRaw = strings.TrimSpace(in.str("msvc.arch", m.Arch, cx.run))
		sdk = strings.TrimSpace(in.str("msvc.sdk", m.SDK, cx.run))
		toolset = strings.TrimSpace(in.str("msvc.toolset", m.Toolset, cx.run))
		if m.Spectre != "" {
			sp := strings.ToLower(strings.TrimSpace(in.str("msvc.spectre", m.Spectre, cx.run)))
			switch sp {
			case "", "false":
				spectre = false
			case "true":
				spectre = true
			default:
				in.fail(fmt.Errorf("msvc.spectre %q 无效（只能是 true 或 false）", sp))
				return
			}
		}
	}

	if !strings.HasPrefix(spec.Platform, "windows/") || spec.Executor != ExecutorHost {
		in.fail(fmt.Errorf("msvc 只能用于 Windows 宿主机 job（当前平台 %q，executor %q）", spec.Platform, spec.Executor))
		return
	}
	arch, err := normalizeMSVCArch(archRaw, spec.Platform)
	if err != nil {
		in.fail(err)
		return
	}
	if sdk != "" && !msvcSDKRe.MatchString(sdk) {
		in.fail(fmt.Errorf("msvc.sdk %q 无效（应为版本号，例如 10.0.22621.0）", sdk))
		return
	}
	if toolset != "" && !msvcToolsetRe.MatchString(toolset) {
		in.fail(fmt.Errorf("msvc.toolset %q 无效（应为工具集版本号，例如 14.42）", toolset))
		return
	}
	spec.MSVC = &MSVC{
		Arch:    arch,
		SDK:     sdk,
		Toolset: toolset,
		Spectre: spectre,
	}
}
