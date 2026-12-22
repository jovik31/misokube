package cniplugin

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github/misokube/pkg/transport/uds"
	"github/misokube/pkg/wire"

	"github.com/containernetworking/cni/pkg/skel"
)

const podArgs = "IgnoreUnknown=1;K8S_POD_NAME=client;K8S_POD_NAMESPACE=blue;K8S_POD_UID=uid-1"

func TestAddRequiresUnambiguousIdentity(t *testing.T) {
	for _, raw := range []string{
		"",
		"OTHER_K8S_POD_NAME=wrong;K8S_POD_NAMESPACE=blue;K8S_POD_UID=uid",
		"K8S_POD_NAME=client;K8S_POD_NAMESPACE=blue",
		"K8S_POD_NAME=;K8S_POD_NAMESPACE=blue;K8S_POD_UID=uid",
		podArgs + ";K8S_POD_UID=uid-2",
	} {
		args := &skel.CmdArgs{ContainerID: "owner", IfName: "eth0", Netns: "/sandbox", Args: raw}
		if err := Add(args, io.Discard, Options{}); err == nil || !strings.Contains(err.Error(), "CNI") {
			t.Fatalf("expected identity error for %q, got %v", raw, err)
		}
	}
}

// Exchange a single framed request through a real Unix socket.
func exchange(t *testing.T, response wire.Response, invoke func(Options) error) (wire.Request, error) {
	t.Helper()
	requests, err := exchanges(t, []wire.Response{response}, invoke)
	return requests[0], err
}

func exchanges(t *testing.T, responses []wire.Response, invoke func(Options) error) ([]wire.Request, error) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "cni.sock")
	listener, err := uds.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	requests := make([]wire.Request, len(responses))
	done := make(chan error, 1)
	go func() {
		for i := range responses {
			conn, err := listener.Accept()
			if err != nil {
				done <- err
				return
			}
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			header, err := uds.ReadRequest(conn, &requests[i])
			if err == nil {
				err = uds.WriteResponse(conn, header.Cmd, header.Flags, &responses[i])
			}
			conn.Close()
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	err = invoke(Options{SocketPath: sock, Timeout: 3 * time.Second})
	select {
	case serverErr := <-done:
		if serverErr != nil {
			t.Fatal(serverErr)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("expected a CNI request, got client error %v", err)
	}
	return requests, err
}

func TestAddRequiresAgentResult(t *testing.T) {
	args := &skel.CmdArgs{ContainerID: "owner", IfName: "eth0", Netns: "/sandbox", Args: podArgs}
	var output bytes.Buffer
	invoke := func(opt Options) error { return Add(args, &output, opt) }
	if _, err := exchange(t, wire.Response{OK: true}, invoke); err == nil || output.Len() != 0 {
		t.Fatal("empty result reported as a successful attachment")
	}
	result := []byte(`{"cniVersion":"1.1.0","ips":[]}`)
	req, err := exchange(t, wire.Response{OK: true, Result: result}, invoke)
	if err != nil || !bytes.Equal(output.Bytes(), result) || req.Cmd != wire.CmdADD ||
		req.PodUID != "uid-1" || req.PodName != "client" || req.PodNamespace != "blue" {
		t.Fatalf("bad ADD %v, request %+v", err, req)
	}
}

func TestDelWithoutPodOrNetNS(t *testing.T) {
	args := &skel.CmdArgs{ContainerID: "owner", IfName: "eth0"}
	invoke := func(opt Options) error { return Del(args, opt) }
	for _, response := range []wire.Response{{Message: "cleanup failed"}, {OK: true}, {OK: true}} {
		req, err := exchange(t, response, invoke)
		if (err == nil) != response.OK || req.Cmd != wire.CmdDEL || req.ContainerID != "owner" || req.IfName != "eth0" || req.NetNS != "" {
			t.Fatalf("unexpected DEL result %v, request %+v", err, req)
		}
	}
	if err := invoke(Options{SocketPath: filepath.Join(t.TempDir(), "missing.sock"), Timeout: time.Second}); err == nil {
		t.Fatal("DEL reported success without reaching the agent")
	}
}

func TestCheckNeedsOnlyAttachment(t *testing.T) {
	args := &skel.CmdArgs{ContainerID: "owner", IfName: "eth0", Netns: "/sandbox"}
	req, err := exchange(t, wire.Response{OK: true}, func(opt Options) error { return Check(args, io.Discard, opt) })
	if err != nil || req.Cmd != wire.CmdCHECK || req.NetNS != args.Netns {
		t.Fatalf("unexpected CHECK result %v, request %+v", err, req)
	}
}
