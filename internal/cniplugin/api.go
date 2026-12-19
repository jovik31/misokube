package cniplugin

import (
	"bytes"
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

func GC(_ *skel.CmdArgs, out io.Writer, opt Options) error {
	return call(wire.Request{Cmd: wire.CmdGC}, out, opt)
}

func Status(_ *skel.CmdArgs, out io.Writer, opt Options) error {
	return call(wire.Request{Cmd: wire.CmdSTATUS}, out, opt)
}

func call(req wire.Request, out io.Writer, opt Options) error {
	req.TimeoutSeconds = int(opt.Timeout.Seconds())
	var resp wire.Response
	if err := uds.NewClientJSON().Call(opt.SocketPath, opt.Timeout, &req, &resp); err != nil {
		return fmt.Errorf("daemon %s: %w", req.Cmd, err)
	}
	log.Printf("CNI %s container=%q interface=%q ok=%t", req.Cmd, req.ContainerID, req.IfName, resp.OK)
	if !resp.OK {
		if resp.Message == "" {
			return fmt.Errorf("daemon rejected %s", req.Cmd)
		}
		return errors.New(resp.Message)
	}
	if req.Cmd == wire.CmdADD && (len(resp.Result) == 0 || bytes.Equal(resp.Result, []byte("null"))) {
		return errors.New("daemon returned no CNI ADD result")
	}
	if len(resp.Result) > 0 {
		_, err := out.Write(resp.Result)
		return err
	}
	return nil
}
