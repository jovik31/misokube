package webhook

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	misokubev1clientset "github/misokube/pkg/generated/clientset/versioned"

	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const shutdownTimeout = 5 * time.Second

type WebhookServer struct {
	port                string
	tlsConfig           *tls.Config
	ready               chan struct{}
	Server              *http.Server
	misokubev1Clientset misokubev1clientset.Interface
	kubernetesClientset kubernetes.Interface
}

func NewWebhookServer(
	misokubeClient misokubev1clientset.Interface,
	k8sClientset kubernetes.Interface,
	tlsConfig *tls.Config,
) *WebhookServer {
	return &WebhookServer{
		port:                serverPort,
		tlsConfig:           tlsConfig,
		ready:               make(chan struct{}),
		misokubev1Clientset: misokubeClient,
		kubernetesClientset: k8sClientset,
	}
}

func (ws *WebhookServer) Ready() <-chan struct{} { return ws.ready }

// Run serves admission requests until the context stops or the server fails.
func (ws *WebhookServer) Run(
	ctx context.Context,
) error {
	if ws.tlsConfig == nil {
		return errors.New("webhook TLS configuration is required")
	}

	router := http.NewServeMux()

	router.HandleFunc(
		validateEndpoint,
		ws.admissionValidationHandler,
	)

	middleware := runMiddleware(
		loggingMiddleware,
		validatingMiddleware,
	)

	ws.Server = &http.Server{
		Addr:              ws.port,
		Handler:           middleware(router),
		TLSConfig:         ws.tlsConfig,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       time.Minute,
	}

	listener, err := net.Listen("tcp", ws.port)
	if err != nil {
		return fmt.Errorf("listen for webhook requests: %w", err)
	}
	defer listener.Close()
	errCh := make(chan error, 1)

	go func() {
		klog.Info(
			"webhook server started",
			"address",
			ws.Server.Addr,
		)

		close(ws.ready)
		errCh <- ws.Server.ServeTLS(listener, "", "")
	}()

	select {
	case err := <-errCh:
		if errors.Is(
			err,
			http.ErrServerClosed,
		) {
			return nil
		}

		return fmt.Errorf(
			"serve webhook: %w",
			err,
		)

	case <-ctx.Done():
		shutdownCtx, cancel :=
			context.WithTimeout(
				context.Background(),
				shutdownTimeout,
			)

		defer cancel()

		if err := ws.Server.Shutdown(
			shutdownCtx,
		); err != nil {
			return fmt.Errorf(
				"stop webhook server: %w",
				err,
			)
		}

		err := <-errCh

		if err != nil &&
			!errors.Is(
				err,
				http.ErrServerClosed,
			) {
			return fmt.Errorf(
				"serve webhook: %w",
				err,
			)
		}

		return nil
	}
}
