//go:build unix

package runner

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

func openNetrcFile(file string) (*os.File, error) {
	//nolint:gosec // G703：按 libcurl 规则只读检查 netrc 文件
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, errors.New("读不了（没有权限）")
		}
		return nil, errors.New("读不了（读取失败）")
	}
	return f, nil
}
