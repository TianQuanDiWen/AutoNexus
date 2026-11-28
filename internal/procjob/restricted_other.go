//go:build !windows

package procjob

import (
	"errors"
	"os/exec"
)

// ApplyRestrictedToken 非 Windows 平台占位实现，直接报错拒绝降级放行。
func ApplyRestrictedToken(cmd *exec.Cmd) (func(), error) {
	return nil, errors.New("受限令牌降权执行仅支持 Windows 平台")
}
