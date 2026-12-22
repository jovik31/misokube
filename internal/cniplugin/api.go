package cniplugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"time"

	"github/misokube/pkg/transport/uds"
	"github/misokube/pkg/wire"

	"github.com/containernetworking/cni/pkg/skel"
)

type Options struct {
	SocketPath string
	Timeout    time.Duration
}

func Add(args *skel.CmdArgs, out io.Writer, opt Options) error {
	return attachment(wire.CmdADD, args, out, opt)
}

func Check(args *skel.CmdArgs, out io.Writer, opt Options) error {
	return attachment(wire.CmdCHECK, args, out, opt)
}

func Del(args *skel.CmdArgs, opt Options) error {
	return attachment(wire.CmdDEL, args, io.Discard, opt)
}

func attachment(cmd wire.Command, args *skel.CmdArgs, out io.Writer, opt Options) error {
	if args == nil || args.ContainerID == "" || args.IfName == "" {
		return errors.New("missing CNI container ID or interface name")
	}
	if cmd != wire.CmdDEL && args.Netns == "" {
		return errors.New("missing CNI network namespace")
	}
	if len(args.Netns) > 512 {
		return errors.New("network namespace path too long")
	}
	req := wire.Request{
		Cmd: cmd, ContainerID: args.ContainerID, IfName: args.IfName,
		NetNS: args.Netns, CNIVersion: detectCNIVersion(args.StdinData),
	}
	// Only ADD needs live Pod identity. DEL must work after both the Pod
	// and its sandbox have disappeared, using the local attachment owner.
	if cmd == wire.CmdADD {
		if err := parsePodIdentity(args.Args, &req); err != nil {
			return err
		}
	}
	req.IdemKey = computeIdemKey(req.Cmd, req.ContainerID, req.NetNS, req.IfName, req.PodNamespace, req.PodName, req.PodUID)
	return call(req, out, opt)
}

func GC(args *skel.CmdArgs, _ io.Writer, opt Options) error {
	if args == nil || !json.Valid(args.StdinData) {
		return errors.New("invalid CNI GC configuration")
	}
	// Preserve duplicate keys and the distinction between absent, null and
	// empty valid-attachment lists for strict validation at the daemon.
	return call(wire.Request{Cmd: wire.CmdGC, GCInput: args.StdinData}, io.Discard, opt)
}

func Status(_ *skel.CmdArgs, out io.Writer, opt Options) error {
	return call(wire.Request{Cmd: wire.CmdSTATUS}, out, opt)
}

func call(req wire.Request, out io.Writer, opt Options) error {
	req.TimeoutSeconds = int(opt.Timeout.Seconds())
	var resp wire.Response
	start := time.Now()
	if err := uds.NewClientJSON().Call(opt.SocketPath, opt.Timeout, &req, &resp); err != nil {
		return fmt.Errorf("daemon %s: %w", req.Cmd, err)
	}
	log.Printf("CNI %s container=%q interface=%q ok=%t duration_us=%d",
		req.Cmd, req.ContainerID, req.IfName, resp.OK, time.Since(start).Microseconds())
	if !resp.OK {
		if resp.Message == "" {
			return fmt.Errorf("daemon rejected %s", req.Cmd)
		}
		return errors.New(resp.Message)
	}
	if req.Cmd == wire.CmdADD && (len(resp.Result) == 0 || bytes.Equal(resp.Result, []byte("null"))) {
		return errors.New("daemon returned no CNI ADD result")
	}
	if req.Cmd == wire.CmdGC && resp.Code != wire.GCComplete {
		return errors.New("daemon does not support CNI attachment recovery")
	}
	if len(resp.Result) > 0 {
		_, err := out.Write(resp.Result)
		return err
	}
	return nil
}
