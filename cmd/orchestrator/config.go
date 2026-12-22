package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	defaultWebhookNamespace = "default"
	defaultWebhookTLSDir    = "/var/run/misokube/webhook-tls"
)

type config struct {
	chartAction      string
	managedTLS       bool
	kubeconfig       string
	resyncPeriod     time.Duration
	webhookNamespace string
	webhookTLSDir    string
}

func parseConfig() config {
	var cfg config
	flag.StringVar(&cfg.chartAction, "chart-action", "", "run a Helm installation check and exit")
	flag.BoolVar(&cfg.managedTLS, "managed-tls", false, "renew chart-managed serving certificates as leader")

	webhookNamespace := os.Getenv("POD_NAMESPACE")
	if webhookNamespace == "" {
		webhookNamespace = defaultWebhookNamespace
	}

	flag.StringVar(
		&cfg.kubeconfig,
		"kubeconfig",
		"",
		"path to kubeconfig file; when empty, in-cluster config is tried first and the default kubeconfig is used as a fallback",
	)

	flag.DurationVar(
		&cfg.resyncPeriod,
		"resync-period",
		0,
		"shared informer resync period; 0 disables resyncing",
	)

	flag.StringVar(
		&cfg.webhookNamespace,
		"webhook-namespace",
		webhookNamespace,
		"namespace that contains the webhook Service",
	)

	flag.StringVar(
		&cfg.webhookTLSDir,
		"webhook-tls-dir",
		defaultWebhookTLSDir,
		"directory containing the issuer CA and webhook TLS certificate and key",
	)

	flag.Parse()

	return cfg
}

func buildRESTConfig(cfg config) (*rest.Config, error) {
	if cfg.kubeconfig != "" {
		restConfig, err := clientcmd.BuildConfigFromFlags(
			"",
			cfg.kubeconfig,
		)
		if err != nil {
			return nil, fmt.Errorf(
				"build kubeconfig %q: %w",
				cfg.kubeconfig,
				err,
			)
		}

		return restConfig, nil
	}

	if restConfig, err := rest.InClusterConfig(); err == nil {
		return restConfig, nil
	}

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()

	clientConfig :=
		clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			loadingRules,
			&clientcmd.ConfigOverrides{},
		)

	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf(
			"build default kubeconfig: %w",
			err,
		)
	}

	return restConfig, nil
}
