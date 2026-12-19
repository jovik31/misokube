//go:build misokube_test_bpffs

package loader

// BPFFSRoot points to a disposable Docker volume in the kernel integration tests.
// The runner can restrict writes under /sys even on a private bpffs mount.
const BPFFSRoot = "/run/test-bpffs"
