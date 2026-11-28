//go:build windows

package procjob

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestBuildAndApplyRestrictedToken(t *testing.T) {
	tok, err := BuildRestrictedToken()
	if err != nil {
		t.Fatalf("BuildRestrictedToken failed: %v", err)
	}
	defer tok.Close()

	// 1. Verify integrity SID is Medium (S-1-16-8192).
	var needed uint32
	_ = windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, nil, 0, &needed)
	buf := make([]byte, needed)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], needed, &needed); err != nil {
		t.Fatalf("GetTokenInformation(TokenIntegrityLevel) failed: %v", err)
	}
	tml := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	if got := tml.Label.Sid.String(); got != "S-1-16-8192" {
		t.Fatalf("expected Medium integrity S-1-16-8192, got %s", got)
	}

	// 2. Verify Administrators SID is deny-only / disabled in token.
	adminSID, _ := windows.StringToSid("S-1-5-32-544")
	groups, err := tok.GetTokenGroups()
	if err != nil {
		t.Fatalf("GetTokenGroups failed: %v", err)
	}
	for _, g := range groups.AllGroups() {
		if windows.EqualSid(g.Sid, adminSID) && g.Attributes&windows.SE_GROUP_ENABLED != 0 {
			t.Fatal("expected Administrators SID to be disabled in restricted token")
		}
	}

	// 3. Verify child process under ApplyRestrictedToken can write to LogonSID-granted jobDir
	//    but is denied writing to owner-only dir (since user SID is omitted from restricted SIDs).
	tmp := t.TempDir()
	jobDir := filepath.Join(tmp, "job")
	createProtectedTestDir(t, jobDir, true)
	ownerOnlyDir := filepath.Join(tmp, "owner_only")
	createProtectedTestDir(t, ownerOnlyDir, false)

	allowedFile := filepath.Join(jobDir, "ok.txt")
	cmdOK := exec.Command("cmd.exe", "/c", "echo ok > "+allowedFile)
	cleanupOK, err := ApplyRestrictedToken(cmdOK)
	if err != nil {
		t.Fatalf("ApplyRestrictedToken failed: %v", err)
	}
	defer cleanupOK()
	if out, err := cmdOK.CombinedOutput(); err != nil {
		t.Fatalf("expected write to jobDir to succeed under restricted token, got %v (%s)", err, string(out))
	}
	if _, err := os.Stat(allowedFile); err != nil {
		t.Fatalf("expected %s to exist: %v", allowedFile, err)
	}

	deniedFile := filepath.Join(ownerOnlyDir, "nope.txt")
	cmdDeny := exec.Command("cmd.exe", "/c", "echo nope > "+deniedFile)
	cleanupDeny, err := ApplyRestrictedToken(cmdDeny)
	if err != nil {
		t.Fatalf("ApplyRestrictedToken failed: %v", err)
	}
	defer cleanupDeny()
	if err := cmdDeny.Run(); err == nil {
		t.Fatalf("expected write to ownerOnlyDir to be denied under WRITE_RESTRICTED without user SID")
	}
	if _, err := os.Stat(deniedFile); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to exist", deniedFile)
	}
}

func createProtectedTestDir(t *testing.T, dir string, grantLogonSID bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("MkdirAll(%s) failed: %v", dir, err)
	}

	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatalf("OpenProcessToken failed: %v", err)
	}
	defer tok.Close()

	tu, err := tok.GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser failed: %v", err)
	}
	sysSID, err := windows.StringToSid("S-1-5-18")
	if err != nil {
		t.Fatal(err)
	}
	adminsSID, err := windows.StringToSid("S-1-5-32-544")
	if err != nil {
		t.Fatal(err)
	}

	const fileAllAccess uint32 = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1FF
	grant := func(sid *windows.SID, perms uint32) windows.EXPLICIT_ACCESS {
		return windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.ACCESS_MASK(perms),
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		}
	}

	entries := []windows.EXPLICIT_ACCESS{
		grant(sysSID, fileAllAccess),
		grant(adminsSID, fileAllAccess),
	}
	if !windows.EqualSid(tu.User.Sid, sysSID) && !windows.EqualSid(tu.User.Sid, adminsSID) {
		entries = append(entries, grant(tu.User.Sid, fileAllAccess))
	}
	if grantLogonSID {
		logonSID, err := findLogonSID(tok)
		if err != nil {
			t.Fatalf("findLogonSID failed: %v", err)
		}
		entries = append(entries, grant(logonSID, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE|windows.FILE_GENERIC_EXECUTE|windows.DELETE))
	}

	dacl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		t.Fatalf("ACLFromEntries(%s) failed: %v", dir, err)
	}
	if err := windows.SetNamedSecurityInfo(
		dir,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil,
	); err != nil {
		t.Fatalf("SetNamedSecurityInfo(%s) failed: %v", dir, err)
	}
}
