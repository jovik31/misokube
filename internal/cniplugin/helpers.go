package cniplugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github/misokube/pkg/wire"
)

func detectCNIVersion(stdin []byte) string {
	type c struct {
		CNIVersion string `json:"cniVersion"`
	}
	var v c
	if err := json.Unmarshal(stdin, &v); err == nil && v.CNIVersion != "" {
		return v.CNIVersion
	}
	return "1.1.0"
}

// parsePodIdentity matches whole CNI_ARGS keys. The runtime may include
// unrelated arguments alongside the Kubernetes identifiers.
func parsePodIdentity(raw string, req *wire.Request) error {
	for field := range strings.SplitSeq(raw, ";") {
		key, value, ok := strings.Cut(field, "=")
		var dest *string
		switch key {
		case "K8S_POD_NAME":
			dest = &req.PodName
		case "K8S_POD_NAMESPACE":
			dest = &req.PodNamespace
		case "K8S_POD_UID":
			dest = &req.PodUID
		default:
			continue
		}
		if !ok || value == "" || *dest != "" {
			return fmt.Errorf("empty or duplicate CNI argument %s", key)
		}
		*dest = value
	}
	if req.PodName == "" || req.PodNamespace == "" || req.PodUID == "" {
		return errors.New("CNI ADD requires Kubernetes Pod name, namespace and UID")
	}
	return nil
}

// computeIdemKey returns a stable idempotency key for a CNI operation.
// It hashes a subset of fields that uniquely identify the intent.
func computeIdemKey(cmd wire.Command, containerID, netns, ifname, podNS, podName, podUID string) string {
	h := sha256.New()
	// Use NUL separators to avoid collisions.
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	write(string(cmd))
	write(containerID)
	write(netns)
	write(ifname)
	write(podNS)
	write(podName)
	write(podUID)
	sum := h.Sum(nil)
	// Return 128-bit hex (shorter, sufficient for dedup) to keep the key compact.
	return hex.EncodeToString(sum[:16])
}
