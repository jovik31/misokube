//go:build linux

package network

// Linux provides Linux network operations used by MIsoKube components.
//
// The exported API uses standard-library types. Linux-specific dependencies,
// such as netlink and network namespace handles, stay inside this package.
type Linux struct {
	podInterfaceGroup uint32
}

// NewLinux creates a Linux network implementation.
func NewLinux() *Linux {
	return &Linux{}
}

// SetPodInterfaceGroup selects the host-side link group for Pod veths created
// or recovered by this instance. Call it before starting Pod networking.
// The default group of zero leaves the kernel's link group untouched.
func (n *Linux) SetPodInterfaceGroup(group uint32) {
	n.podInterfaceGroup = group
}

// Veth identifies the host side of a pod veth pair.
type Veth struct {
	HostName    string
	HostIfIndex int
}
