$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$machine = $null
$keyPath = 'SOFTWARE\AutoNexus'
$createdDirectory = $false
$createdKey = $false
try {
    $binary = [IO.File]::ReadAllBytes($env:AUTONEXUS_INSTALL_EXE)

    # 必须新建安装目录。现有目录可能包含单独设置权限的文件，便携版目录也不能直接复用。
    $acl = New-Object System.Security.AccessControl.DirectorySecurity
    # OWNER RIGHTS 防止同一账号以普通权限运行时，凭所有者身份修改提权后创建的文件 ACL。
    $acl.SetSecurityDescriptorSddlForm('O:BAG:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)(A;OICI;RC;;;S-1-3-4)')
    $registryACL = New-Object System.Security.AccessControl.RegistrySecurity
    $registryACL.SetSecurityDescriptorSddlForm('O:BAG:BAD:P(A;;KA;;;SY)(A;;KA;;;BA)(A;;KR;;;BU)')
    $machine = [Microsoft.Win32.RegistryKey]::OpenBaseKey([Microsoft.Win32.RegistryHive]::LocalMachine, [Microsoft.Win32.RegistryView]::Registry64)

    # 32 位和 64 位 PowerShell 使用同一个系统安装路径。
    $windows = $machine.OpenSubKey('SOFTWARE\Microsoft\Windows\CurrentVersion')
    try {
        $programFiles = $windows.GetValue('ProgramFilesDir')
    } finally {
        $windows.Dispose()
    }
    if (!$programFiles) { throw 'Could not find the Windows Program Files directory.' }
    $root = Join-Path $programFiles 'AutoNexus'
    $exe = Join-Path $root 'autonexus.exe'
    $existing = $machine.OpenSubKey($keyPath)
    if ($null -ne $existing) {
        $existing.Dispose()
        throw 'A machine-wide AutoNexus installation is already registered.'
    }

    $null = New-Item -Path $root -ItemType Directory
    $createdDirectory = $true
    Set-Acl -LiteralPath $root -AclObject $acl

    # 只复制可执行文件的内容，让新文件继承安装目录的 ACL。
    [IO.File]::WriteAllBytes($exe, $binary)

    $key = $machine.CreateSubKey($keyPath, [Microsoft.Win32.RegistryKeyPermissionCheck]::ReadWriteSubTree, [Microsoft.Win32.RegistryOptions]::None, $registryACL)
    $createdKey = $true
    try {
        $key.SetValue('InstallDir', $root, [Microsoft.Win32.RegistryValueKind]::String)
    } finally {
        $key.Dispose()
    }
} catch {
    # 直接写入 stderr，避免 PowerShell 将错误记录序列化为 CLIXML。
    [Console]::Error.WriteLine($_.Exception.GetBaseException().Message)
    if ($createdKey) {
        try { $machine.DeleteSubKey($keyPath, $false) }
        catch { [Console]::Error.WriteLine("无法清理本次新建的 AutoNexus 登记项：$($_.Exception.GetBaseException().Message)") }
    }
    if ($createdDirectory) {
        try {
            [IO.File]::Delete($exe)
            [IO.Directory]::Delete($root)
        } catch { [Console]::Error.WriteLine("无法清理本次新建的 AutoNexus 安装目录：$($_.Exception.GetBaseException().Message)") }
    }
    exit 1
} finally {
    if ($null -ne $machine) { $machine.Dispose() }
}

Write-Output $root
