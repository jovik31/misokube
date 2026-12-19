//go:build !misokube_test_bpffs

package loader

// BPFFSRoot is the node's BPF filesystem mount for pinned TC maps.
const BPFFSRoot = "/sys/fs/bpf"
