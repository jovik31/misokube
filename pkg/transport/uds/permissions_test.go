package uds

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestValidateSocketPermissions_OK(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "nm.sock")

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	_ = os.Chmod(dir, 0o700)
	_ = os.Chmod(sock, 0o600)

	// In test environments we are usually not root; disable root-owner check.
	if err := ValidateSocketPermissions(sock, WithRequireRootOwner(false)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateSocketPermissions_WorldWritableDir(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0o777)
	sock := filepath.Join(dir, "nm.sock")

	// create a socket to satisfy later checks
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	err = ValidateSocketPermissions(sock, WithRequireRootOwner(false))
	if err == nil {
		t.Fatalf("expected error for world-writable dir")
	}
}

func TestValidateSocketPermissions_WorldWritableSocket(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "nm.sock")

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	_ = os.Chmod(dir, 0o700)
	_ = os.Chmod(sock, 0o622)

	err = ValidateSocketPermissions(sock, WithRequireRootOwner(false))
	if err == nil {
		t.Fatalf("expected error for world-writable socket")
	}
}

func TestValidateSocketPermissions_GroupWritableDisallowed(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "nm.sock")

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	_ = os.Chmod(dir, 0o700)
	_ = os.Chmod(sock, 0o660)

	// Default disallows group write
	err = ValidateSocketPermissions(sock, WithRequireRootOwner(false))
	if err == nil {
		t.Fatalf("expected error for group-writable socket with AllowGroupWrite=false")
	}

	// Allow group write now
	err = ValidateSocketPermissions(sock, WithRequireRootOwner(false), WithAllowGroupWrite(true))
	if err != nil {
		t.Fatalf("unexpected error with AllowGroupWrite: %v", err)
	}
}

func TestListenPreservesNonSocketPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing")
	if err := os.WriteFile(path, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{path, link} {
		if ln, err := Listen(target); err == nil {
			ln.Close()
			t.Fatalf("replaced %s", target)
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != "preserve" {
			t.Fatalf("changed %s", target)
		}
	}
}

func TestListenRecoversOnlyStaleSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.sock")
	active, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	if second, err := Listen(path); err == nil {
		second.Close()
		t.Fatal("took over active socket")
	}
	active.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if fi, err := os.Lstat(path); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("expected socket with mode 0600")
	}
}

func TestRefuseWritableSocketDirectory(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "agent.sock")
	if err := os.Chmod(dir, 0770); err != nil {
		t.Fatal(err)
	}
	if ln, err := Listen(sock); err == nil {
		ln.Close()
		t.Fatal("accepted group-writable parent")
	}
}
