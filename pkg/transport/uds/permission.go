package uds

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// PermOptions controls how ValidateSocketPermissions enforces ownership & modes.
type PermOptions struct {
	// Require root ownership by default. Local tests can use the current user.
	RequireRootOwner bool
	// If true, allow group-writable socket (e.g., 0660). Default: false.
	AllowGroupWrite bool
	// If set, require socket's group id to match this value.
	AllowedGID *uint32
}

// PermOption is a functional option for ValidateSocketPermissions.
type PermOption func(*PermOptions)

func WithRequireRootOwner(b bool) PermOption { return func(o *PermOptions) { o.RequireRootOwner = b } }
func WithAllowGroupWrite(b bool) PermOption  { return func(o *PermOptions) { o.AllowGroupWrite = b } }
func WithAllowedGID(gid uint32) PermOption   { return func(o *PermOptions) { o.AllowedGID = &gid } }

// ValidateSocketPermissions checks that:
//   - the parent is a trusted directory without group or world write access
//   - the path is a Unix domain socket
//   - the socket is NOT world-writable
//   - if AllowGroupWrite=false, the socket is NOT group-writable
//   - if RequireRootOwner=true, the socket owner uid == 0
//   - if AllowedGID is set, the socket gid matches it
//
// Typical secure settings:
//
//	dir: 0700 or 0755
//	sock: 0600 (or 0660 if AllowGroupWrite with a controlled group)
func ValidateSocketPermissions(sock string, opts ...PermOption) error {
	// defaults
	o := &PermOptions{
		RequireRootOwner: true,
		AllowGroupWrite:  false,
	}
	for _, fn := range opts {
		fn(o)
	}

	uid := uint32(0)
	if !o.RequireRootOwner {
		uid = uint32(os.Geteuid())
	}
	return validateSocket(sock, uid, o.AllowGroupWrite, o.AllowedGID)
}

// The NodeAgent and CNI share an effective UID (root on a worker).
func validateProcessSocket(sock string) error {
	return validateSocket(sock, uint32(os.Geteuid()), false, nil)
}

func validateSocket(sock string, uid uint32, allowGroupWrite bool, gid *uint32) error {
	if err := validateDirectory(filepath.Dir(sock), uid); err != nil {
		return err
	}

	fi, err := os.Lstat(sock)
	if err != nil {
		return fmt.Errorf("stat socket %q: %w", sock, err)
	}
	if (fi.Mode() & fs.ModeSocket) == 0 {
		return fmt.Errorf("%q is not a unix domain socket", sock)
	}
	perm := fi.Mode().Perm()
	if isWorldWritable(perm) {
		return fmt.Errorf("socket %q is world-writable (%#o); refused", sock, perm)
	}
	if !allowGroupWrite && isGroupWritable(perm) {
		return fmt.Errorf("socket %q is group-writable (%#o) but AllowGroupWrite=false", sock, perm)
	}

	return validateOwner(fi, uid, gid)
}

func validateDirectory(dir string, uid uint32) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat socket directory: %w", err)
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("socket directory %q must be a directory without group or world write access", dir)
	}
	return validateOwner(fi, uid, nil)
}

func validateOwner(fi fs.FileInfo, uid uint32, gid *uint32) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uid {
		return fmt.Errorf("%q must be owned by uid %d", fi.Name(), uid)
	}
	if gid != nil && st.Gid != *gid {
		return fmt.Errorf("%q must belong to gid %d", fi.Name(), *gid)
	}
	return nil
}

func isWorldWritable(perm fs.FileMode) bool { return (perm & 0o002) != 0 }
func isGroupWritable(perm fs.FileMode) bool { return (perm & 0o020) != 0 }
