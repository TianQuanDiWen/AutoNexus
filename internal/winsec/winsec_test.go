//go:build windows

package winsec

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCheckReparsePointChain(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "worktrees")
	valid := filepath.Join(root, "wt1")
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(valid, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}

	if err := CheckReparsePointChain(root, valid); err != nil {
		t.Fatalf("expected valid subdir to pass, got: %v", err)
	}
	if err := CheckReparsePointChain(root, outside); err == nil {
		t.Fatal("expected outside path to be rejected")
	}

	junction := filepath.Join(root, "junc")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J failed: %v (%s)", err, string(out))
	}
	if err := CheckReparsePointChain(root, junction); err == nil {
		t.Fatal("expected junction to be rejected")
	}
	nestedUnderJunction := filepath.Join(junction, "sub")
	_ = os.MkdirAll(nestedUnderJunction, 0755)
	if err := CheckReparsePointChain(root, nestedUnderJunction); err == nil {
		t.Fatal("expected path under junction to be rejected")
	}

	// Ancestor directory of allowed_root is a junction -> must also be rejected.
	parentJunc := filepath.Join(tmp, "parent_junc")
	out2, err := exec.Command("cmd", "/c", "mklink", "/J", parentJunc, root).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J parent failed: %v (%s)", err, string(out2))
	}
	if err := CheckReparsePointChain(filepath.Join(parentJunc, "wt1"), filepath.Join(parentJunc, "wt1")); err == nil {
		t.Fatal("expected allowed_root with junction ancestor to be rejected")
	}
}

func TestOpenPinnedDirectoryBlocksRenameAndRejectsJunction(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "worktrees")
	wt := filepath.Join(root, "wt_ok")
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(wt, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}

	closer, err := OpenPinnedDirectory(root, wt)
	if err != nil {
		t.Fatalf("OpenPinnedDirectory failed on valid directory: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = closer.Close()
		}
	}()

	// Writing, reading, and removing files inside the pinned directory must still work.
	probeFile := filepath.Join(wt, "probe.txt")
	if err := os.WriteFile(probeFile, []byte("ok"), 0644); err != nil {
		t.Fatalf("expected write inside pinned dir to succeed: %v", err)
	}
	if err := os.Remove(probeFile); err != nil {
		t.Fatalf("expected remove file inside pinned dir to succeed: %v", err)
	}

	// Renaming or removing the pinned directory itself must be blocked by the kernel handle.
	renamed := filepath.Join(root, "wt_renamed")
	if err := os.Rename(wt, renamed); err == nil {
		t.Fatal("expected os.Rename on pinned directory to fail while locked")
	}
	if err := os.Remove(wt); err == nil {
		t.Fatal("expected os.Remove on pinned directory to fail while locked")
	}

	if err := closer.Close(); err != nil {
		t.Fatalf("closer.Close failed: %v", err)
	}
	closed = true

	if err := os.Rename(wt, renamed); err != nil {
		t.Fatalf("expected os.Rename after Close to succeed: %v", err)
	}

	junction := filepath.Join(root, "junc")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J failed: %v (%s)", err, string(out))
	}
	if c, err := OpenPinnedDirectory(root, junction); err == nil {
		_ = c.Close()
		t.Fatal("expected OpenPinnedDirectory to reject junction")
	}

	parentJunc := filepath.Join(tmp, "pinned_parent_junc")
	out2, err := exec.Command("cmd", "/c", "mklink", "/J", parentJunc, tmp).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J parent failed: %v (%s)", err, string(out2))
	}
	if c, err := OpenPinnedDirectory(filepath.Join(parentJunc, "worktrees"), filepath.Join(parentJunc, "worktrees", "wt_renamed")); err == nil {
		_ = c.Close()
		t.Fatal("expected OpenPinnedDirectory to reject allowed_root under junction ancestor")
	}
}
