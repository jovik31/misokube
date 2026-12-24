package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github/misokube/internal/bootstrap"
	"github/misokube/internal/tenantcontroller"
	"github/misokube/internal/webhook"
	misokubeclient "github/misokube/pkg/generated/clientset/versioned"
	misokubeinformers "github/misokube/pkg/generated/informers/externalversions"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"
)

func run(
	ctx context.Context,
	cfg config,
	logger klog.Logger,
) error {
	restConfig, err := buildRESTConfig(cfg)
	if err != nil {
		return err
	}

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf(
			"create kubernetes client: %w",
			err,
		)
	}

	if cfg.chartAction != "" {
		images := map[string]string{
			"daemon": os.Getenv("DAEMON_IMAGE"), "cni": os.Getenv("CNI_IMAGE"),
			"orchestrator": os.Getenv("ORCHESTRATOR_IMAGE"), "tenant-api": os.Getenv("TENANT_API_IMAGE"),
		}
		if err := bootstrap.Run(ctx, kubeClient, cfg.chartAction, os.Getenv("CLUSTER_POD_CIDR"),
			os.Getenv("MISOKUBE_KUBE_PROXY_MODE"), images); err != nil {
			return err
		}
		logger.Info("Helm platform checks passed", "action", cfg.chartAction)
		return nil
	}

	misokubeClient, err := misokubeclient.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf(
			"create MIsoKube client: %w",
			err,
		)
	}

	metricsClient, err := metricsclient.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf(
			"create metrics client: %w",
			err,
		)
	}

	tlsConfig, caBundle, err := webhook.LoadServingTLS(
		webhook.WebhookServiceName,
		cfg.webhookNamespace,
		cfg.webhookTLSDir,
	)
	if err != nil {
		return fmt.Errorf(
			"prepare webhook TLS: %w",
			err,
		)
	}

	webhookServer := webhook.NewWebhookServer(
		misokubeClient,
		kubeClient,
		tlsConfig,
	)

	coreFactory := informers.NewSharedInformerFactory(
		kubeClient,
		cfg.resyncPeriod,
	)

	misokubeFactory := misokubeinformers.NewSharedInformerFactory(
		misokubeClient,
		cfg.resyncPeriod,
	)

	nodeInformer := coreFactory.
		Core().
		V1().
		Nodes()

	tenantInformer := misokubeFactory.
		MIsoKube().
		V1().
		Tenants()

	controller := tenantcontroller.New(
		logger,
		misokubeClient,
		kubeClient,
		metricsClient,
		tenantInformer.Informer(),
		tenantInformer.Lister(),
		nodeInformer.Informer(),
		nodeInformer.Lister(),
	)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Request informers before Start so the factories start all required caches.
	coreFactory.Start(runCtx.Done())
	misokubeFactory.Start(runCtx.Done())

	webhookErr := make(chan error, 1)

	go func() {
		webhookErr <- webhookServer.Run(runCtx)
	}()

	select {
	case <-webhookServer.Ready():
	case err := <-webhookErr:
		return fmt.Errorf("start Pod admission listener: %w", err)
	case <-runCtx.Done():
		return nil
	}
	identity, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("get tenant controller election identity: %w", err)
	}
	identity += "/" + string(uuid.NewUUID())
	controllerErr := make(chan error, 1)
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: "misokube-orchestrator", Namespace: cfg.webhookNamespace},
			Client:     kubeClient.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
		},
		LeaseDuration: 15 * time.Second,
		RenewDeadline: 10 * time.Second,
		RetryPeriod:   2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leaderCtx context.Context) {
				err := webhook.EnsureMutatingWebhookConfiguration(leaderCtx, kubeClient, cfg.webhookNamespace, caBundle)
				if err != nil {
					err = fmt.Errorf("register Pod admission webhook: %w", err)
				} else {
					if cfg.managedTLS {
						go bootstrap.RunRenewal(leaderCtx, kubeClient.CoreV1().Secrets(cfg.webhookNamespace))
					}
					go controller.RunPolicyHealth(leaderCtx, cfg.webhookNamespace)
					err = controller.Run(leaderCtx)
				}
				select {
				case controllerErr <- err:
				case <-leaderCtx.Done():
				}
			},
			OnStoppedLeading: func() {},
		},
	})
	if err != nil {
		return fmt.Errorf("prepare tenant controller election: %w", err)
	}
	go func() {
		elector.Run(runCtx)
		select {
		case controllerErr <- errors.New("tenant controller leadership ended"):
		case <-runCtx.Done():
		}
	}()

	logger.Info(
		"orchestrator started",
		"webhookService",
		webhook.WebhookServiceName,
		"webhookNamespace",
		cfg.webhookNamespace,
	)

	defer logger.Info("orchestrator stopped")

	select {
	case <-ctx.Done():
		return nil

	case err := <-controllerErr:
		cancel()

		if err == nil {
			return fmt.Errorf(
				"tenant controller stopped unexpectedly",
			)
		}

		if ctx.Err() != nil {
			return nil
		}

		return fmt.Errorf(
			"tenant controller stopped: %w",
			err,
		)

	case err := <-webhookErr:
		cancel()

		if err == nil {
			return fmt.Errorf(
				"webhook server stopped unexpectedly",
			)
		}

		if ctx.Err() != nil {
			return nil
		}

		return fmt.Errorf(
			"webhook server stopped: %w",
			err,
		)
	}
}
