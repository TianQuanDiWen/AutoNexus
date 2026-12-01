package executor

import (
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var multiByteToWideChar = windows.NewLazySystemDLL("kernel32.dll").NewProc("MultiByteToWideChar")

func decodeWindowsOEM(line string) string {
	if line == "" {
		return line
	}
	const oemCodePage = 1 // 使用系统 OEM 代码页（CP_OEMCP）。
	input := unsafe.Pointer(unsafe.StringData(line))
	decoded := make([]uint16, len(line))
	n, _, _ := multiByteToWideChar.Call(oemCodePage, 0, uintptr(input), uintptr(len(line)),
		uintptr(unsafe.Pointer(&decoded[0])), uintptr(len(decoded)))
	if n == 0 {
		return line
	}
	return string(utf16.Decode(decoded[:n]))
}
