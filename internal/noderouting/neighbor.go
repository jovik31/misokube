package noderouting

import "github/misokube/pkg/network"

func neighborFor(ifIndex int, node RemoteNode) network.Neighbor {
	return network.Neighbor{
		IfIndex: ifIndex,
		IP:      node.VTEPIP,
		MAC:     node.VTEPMAC,
	}
}
