//go:build !windows

package executor

func decodeWindowsOEM(line string) string { return line }
