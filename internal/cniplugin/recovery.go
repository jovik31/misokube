package cniplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github/misokube/pkg/wire"
	strictjson "sigs.k8s.io/json"
)

// RecoveryCommand is invoked by a node operator, never by the CNI dispatcher.
// Keep CRI access on the host. The agent has no runtime socket and accepts
// only an exact observed owner plus a fresh, unfiltered sandbox inventory.
func RecoveryCommand(args []string, out io.Writer, opt Options) error {
	return runRecovery(args, out, opt, localSandboxes)
}

func runRecovery(args []string, out io.Writer, opt Options, inventory func() ([]wire.Sandbox, error)) error {
	list := len(args) == 1 && args[0] == "--list-orphans"
	if !list && (len(args) != 5 || args[0] != "--recover-orphan") {
		return errors.New("usage: tenantcni --list-orphans | --recover-orphan CONTAINER_ID IFNAME POD_UID IP")
	}
	var raw bytes.Buffer
	if err := call(wire.Request{Cmd: wire.CmdListOrphans}, &raw, opt); err != nil {
		return err
	}
	var report wire.OrphanReport
	if err := json.Unmarshal(raw.Bytes(), &report); err != nil || report.Owners == nil {
		return errors.New("invalid daemon owner report")
	}
	if list {
		return json.NewEncoder(out).Encode(report)
	}
	if report.Warning != "" {
		return errors.New(report.Warning)
	}
	for _, owner := range report.Owners {
		if owner.ContainerID != args[1] || owner.IfName != args[2] || owner.PodUID != args[3] || owner.IP != args[4] {
			continue
		}
		sandboxes, err := inventory()
		if err != nil {
			return err
		}
		return call(wire.Request{
			Cmd: wire.CmdRecoverOrphan, Orphan: &owner, Sandboxes: sandboxes,
		}, io.Discard, opt)
	}
	return errors.New("no matching unresolved owner")
}

func localSandboxes() ([]wire.Sandbox, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, path := range []string{"/usr/local/bin/crictl", "/usr/bin/crictl"} {
		cmd := exec.CommandContext(ctx, path, "--runtime-endpoint", "unix:///run/containerd/containerd.sock", "pods", "-o", "json")
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		data, err := cmd.Output()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list local containerd sandboxes: %w", err)
		}
		return decodeSandboxes(data)
	}
	return nil, errors.New("crictl unavailable in /usr/local/bin or /usr/bin")
}

func decodeSandboxes(data []byte) ([]wire.Sandbox, error) {
	var list struct {
		Items json.RawMessage `json:"items"`
	}
	if fields, err := strictjson.UnmarshalStrict(data, &list); err != nil || len(fields) != 0 {
		return nil, errors.New("invalid crictl sandbox list")
	}
	var items []struct {
		ID       string `json:"id"`
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	if fields, err := strictjson.UnmarshalStrict(list.Items, &items, strictjson.DisallowDuplicateFields); err != nil || len(fields) != 0 || len(items) == 0 {
		return nil, errors.New("empty or ambiguous crictl sandbox list")
	}
	out := make([]wire.Sandbox, len(items))
	for i, item := range items {
		if item.ID == "" || item.Metadata.UID == "" {
			return nil, errors.New("sandbox missing ID or Pod UID")
		}
		out[i] = wire.Sandbox{ID: item.ID, PodUID: item.Metadata.UID}
	}
	return out, nil
}
