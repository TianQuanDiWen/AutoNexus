package desktop

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"autonexus/internal/winsec"
	"golang.org/x/sys/windows/registry"
)

var errProtectedDeployment = errors.New("管理员登录自启需要受保护的 Windows 安装。请运行 autonexus.exe -install，再从安装目录启动")

const deploymentRegistryPath = `SOFTWARE\AutoNexus`

// IsProtectedDeployment 在创建配置文件前判断当前进程是否从受保护的安装目录启动。
func IsProtectedDeployment(configPath string) bool {
	_, _, err := resolveDeployment(configPath, true)
	return err == nil
}

// protectedDeployment 返回系统登记的安装目录和当前配置路径。
// 安装程序负责设置 ACL。这里检查可执行文件、工作目录和路径重定向，确保登记信息只用于对应的安装。
func protectedDeployment(configPath string) (string, string, error) {
	return resolveDeployment(configPath, false)
}

func resolveDeployment(configPath string, allowNewConfig bool) (string, string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, deploymentRegistryPath, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", "", errProtectedDeployment
	}
	defer key.Close()
	root, typ, err := key.GetStringValue("InstallDir")
	if err != nil || typ != registry.SZ || !filepath.IsAbs(root) {
		return "", "", errProtectedDeployment
	}
	exe, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	configPath, err = filepath.Abs(configPath)
	if err != nil {
		return "", "", err
	}
	root = filepath.Clean(root)
	checkPath := configPath
	if allowNewConfig {
		// 全新安装在提权后才创建 config.json。配置文件尚不存在时，检查其所在目录。
		if _, err := os.Lstat(configPath); os.IsNotExist(err) {
			checkPath = filepath.Dir(configPath)
		}
	}
	if !matchesDeploymentPaths(root, exe, cwd, checkPath) {
		return "", "", errProtectedDeployment
	}
	return root, configPath, nil
}

func matchesDeploymentPaths(root, exe, cwd, configPath string) bool {
	return strings.EqualFold(filepath.Clean(exe), filepath.Join(root, "autonexus.exe")) &&
		strings.EqualFold(filepath.Clean(cwd), root) &&
		winsec.CheckReparsePointChain(root, exe) == nil &&
		winsec.CheckReparsePointChain(root, configPath) == nil
}
