package toolchain

import (
	"context"
	"fmt"
	"os"
	"time"
)

// Ensured 是 Ensure 中一个 runtime 的结果。
type Ensured struct {
	Ref
	Dir      string
	Reused   bool
	Source   string
	Fallback *FallbackNotice
	Duration time.Duration
}

// Ensure 使用默认官方源确保 refs 中的 runtime 都已装到 root。
func Ensure(ctx context.Context, root string, refs []Ref, progress func(*Ensured)) ([]*Ensured, *Env, error) {
	return defaultInstaller.Ensure(ctx, root, refs, progress)
}

// Ensure 确保 refs 中的 runtime 都已装到 root（已装好的直接复用，缺少的按源下载、校验、安装），刷新最后使用时间并计算环境变量。
func (ins *Installer) Ensure(ctx context.Context, root string, refs []Ref, progress func(*Ensured)) ([]*Ensured, *Env, error) {
	out := make([]*Ensured, 0, len(refs))
	mounts := make([]Mounted, 0, len(refs))
	for _, ref := range refs {
		start := time.Now()
		in, err := ins.Install(ctx, root, ref)
		if err != nil {
			return out, nil, err
		}
		now := time.Now()
		_ = os.Chtimes(in.Dir, now, now)
		e := &Ensured{
			Ref:      ref,
			Dir:      in.Dir,
			Reused:   in.Reused,
			Source:   in.Source,
			Fallback: in.Fallback,
			Duration: now.Sub(start),
		}
		out = append(out, e)
		mounts = append(mounts, Mounted{Mount: in.Dir, Meta: in.Meta})
		if progress != nil {
			progress(e)
		}
	}
	env, err := Environment(mounts)
	if err != nil {
		return out, nil, err
	}
	return out, env, nil
}

// SourceText 说明 runtime 是怎么来的（写进任务日志）。
func SourceText(reused bool, d time.Duration) string {
	if reused {
		return "已安装，直接使用"
	}
	return "下载并安装，用时 " + d.Round(time.Millisecond).String()
}

// InstallSummary 返回包含本地复用、实际下载源（脱敏后）及回退说明的任务日志文本。
func InstallSummary(reused bool, source string, fb *FallbackNotice, d time.Duration) string {
	if reused {
		return SourceText(true, d)
	}
	dur := d.Round(time.Millisecond).String()
	if fb != nil {
		return fmt.Sprintf("源 %s %s失败（%s），已回退官方源 %s 下载并安装，用时 %s", fb.FromSource, fb.Stage, fb.Reason, source, dur)
	}
	if source != "" {
		return fmt.Sprintf("从 %s 下载并安装，用时 %s", source, dur)
	}
	return SourceText(false, d)
}
