//go:build windows

package runner

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

func openNetrcFile(file string) (*os.File, error) {
	//nolint:gosec // G703：按 libcurl 规则只读检查 netrc 文件
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_INVALID_NAME) ||
		errors.Is(err, windows.ERROR_DIRECTORY) {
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
