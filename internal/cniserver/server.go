package cniserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"syscall"
	"time"

	"github/misokube/internal/nodeipam"
	"github/misokube/internal/podnetwork"
	"github/misokube/pkg/transport/uds"
	"github/misokube/pkg/wire"

	tenantclient "github/misokube/pkg/generated/clientset/versioned/typed/misokube.com/v1"
	"k8s.io/apimachinery/pkg/types"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
)

const (
	fallbackCNIVersion = "1.1.0"
	connectionTimeout  = 60 * time.Second
)

// podNetwork is the local Pod network API that the CNI server uses.
type podNetwork interface {
	AddPod(context.Context, podnetwork.Request) (podnetwork.Result, error)
	DelPod(context.Context, podnetwork.Request) error
	CheckPod(context.Context, podnetwork.Request) error
	Allocations() []nodeipam.Allocation
	RetireOrphan(context.Context, nodeipam.Allocation, bool) error
}

// Authority supplies live API reads for ADD and orphan recovery. DEL must
// work without it.
type Authority struct {
	Core    coreclient.CoreV1Interface
	Tenants tenantclient.TenantInterface
	NodeUID types.UID
	// AttachmentEpoch returns zero while fenced and changes on recovery.
	AttachmentEpoch func() uint64
	// Live checks local progress even when policy is fenced. Optional for kube-proxy.
	Live func() bool
}

// Server receives CNI requests through a Unix domain socket.
type Server struct {
	// GC must not overlap any part of ADD (including live authorization
	// or rollback) or DEL. Leave normal concurrent CNI requests unchanged.
	attachments       sync.RWMutex
	socketPath        string
	nodeName          string
	authority         Authority
	podNetwork        podNetwork
	defaultCNIVersion string
}

// New creates a CNI server.
func New(
	socketPath string,
	nodeName string,
	authority Authority,
	podNetwork podNetwork,
	defaultCNIVersion string,
) (*Server, error) {
	if socketPath == "" {
		return nil, errors.New("cniserver: socket path is empty")
	}

	if nodeName == "" {
		return nil, errors.New("cniserver: node name is empty")
	}

	if authority.Core == nil || authority.Tenants == nil || authority.AttachmentEpoch == nil || authority.NodeUID == "" {
		return nil, errors.New("cniserver: incomplete attachment authority")
	}

	if podNetwork == nil {
		return nil, errors.New("cniserver: pod network is nil")
	}

	if defaultCNIVersion == "" {
		defaultCNIVersion = fallbackCNIVersion
	}

	return &Server{
		socketPath:        socketPath,
		nodeName:          nodeName,
		authority:         authority,
		podNetwork:        podNetwork,
		defaultCNIVersion: defaultCNIVersion,
	}, nil
}

// Run serves CNI requests until the context stops or the listener fails.
func (s *Server) Run(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	listener, err := uds.Listen(s.socketPath)
	if err != nil {
		return fmt.Errorf(
			"listen on %s: %w",
			s.socketPath,
			err,
		)
	}
	defer listener.Close()

	stop := make(chan struct{})
	defer close(stop)

	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()

		case <-stop:
		}
	}()

	log.Printf(
		"cniserver listening on %s",
		s.socketPath,
	)

	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.ECONNABORTED) ||
				errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
				time.Sleep(50 * time.Millisecond)
				continue
			}

			return fmt.Errorf(
				"accept CNI connection: %w",
				err,
			)
		}

		_ = conn.SetDeadline(
			time.Now().Add(connectionTimeout),
		)

		go s.handleConn(ctx, conn)
	}
}

func (s *Server) handleConn(
	parent context.Context,
	conn net.Conn,
) {
	defer conn.Close()

	var req wire.Request

	header, err := uds.ReadRequest(
		conn,
		&req,
	)
	if err != nil {
		if !errors.Is(err, io.EOF) &&
			!errors.Is(err, io.ErrUnexpectedEOF) {
			log.Printf(
				"cniserver read request: %v",
				err,
			)
		}

		return
	}

	ctx, cancel := requestContext(
		parent,
		req.TimeoutSeconds,
	)
	defer cancel()

	response := s.handleRequest(ctx, &req)

	if err := uds.WriteResponse(
		conn,
		header.Cmd,
		header.Flags,
		response,
	); err != nil {
		log.Printf(
			"cniserver write response: %v",
			err,
		)
	}
}

func requestContext(
	parent context.Context,
	timeoutSeconds int,
) (context.Context, context.CancelFunc) {
	if timeoutSeconds <= 0 {
		return context.WithCancel(parent)
	}

	return context.WithTimeout(
		parent,
		time.Duration(timeoutSeconds)*time.Second,
	)
}
