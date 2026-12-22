package noderouting

import "github/misokube/pkg/network"

func routeFor(ifIndex int, node RemoteNode) network.Route {
	return network.Route{
		Prefix:  node.PodCIDR,
		IfIndex: ifIndex,
		Gateway: node.VTEPIP,
		OnLink:  true,
	}
}
