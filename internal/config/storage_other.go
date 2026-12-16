//go:build !windows

package config

import "os"

func createConfigTemp(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
}

func replaceConfigPath(tmp, path string) error {
	return os.Rename(tmp, path)
}
