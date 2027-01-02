package main

import (
	"flag"
	"os"
	"testing"
)

func TestProbeFlags(t *testing.T) {
	oldArgs, oldFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = oldArgs, oldFlags })
	for _, probe := range []string{"--check-live", "--check-ready"} {
		os.Args = []string{"daemon", probe}
		flag.CommandLine = flag.NewFlagSet("daemon", flag.ContinueOnError)
		cfg := parseConfig()
		if cfg.checkLive != (probe == "--check-live") || cfg.checkReady != (probe == "--check-ready") {
			t.Fatalf("probe %s: got live=%t ready=%t", probe, cfg.checkLive, cfg.checkReady)
		}
	}
}

func TestServiceMetricsPortFlags(t *testing.T) {
	oldArgs, oldFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = oldArgs, oldFlags })
	t.Setenv("MISOKUBE_KUBE_PROXY_MODE", "none")
	for _, tc := range []struct {
		env  string
		args []string
		want uint16
	}{
		{"", nil, 0},
		{"0", nil, 0},
		{"9965", nil, 9965},
		{"9965", []string{"--service-metrics-port=0"}, 0},
		{"invalid", []string{"--service-metrics-port=1024"}, 1024},
		{"9965", []string{"--service-metrics-port=65535"}, 65535},
		{"9965", []string{"--kube-proxy-mode=iptables"}, 0},
		{"bad", []string{"--kube-proxy-mode=nftables"}, 0},
		{"9965", []string{"--kube-proxy-mode=auto"}, 0},
		{"9965", []string{"--kube-proxy-mode="}, 0},
	} {
		t.Setenv("MISOKUBE_SERVICE_METRICS_PORT", tc.env)
		os.Args = append([]string{"daemon"}, tc.args...)
		flag.CommandLine = flag.NewFlagSet("daemon", flag.ContinueOnError)
		if got, err := parseConfig().metricsPort(); err != nil || got != tc.want {
			t.Errorf("env %q args %v: got %d, %v, want %d", tc.env, tc.args, got, err, tc.want)
		}
	}
}

func TestServiceMetricsPortRejectsInvalidNativeSettings(t *testing.T) {
	for _, raw := range []string{"1", "1023", "65536", "-1", "+9965", "00", "09965", " 9965", "9965 ", "127.0.0.1:9965", "bad"} {
		cfg := config{kubeProxyMode: "none", serviceMetricsPort: raw}
		if port, err := cfg.metricsPort(); err == nil || port != 0 {
			t.Errorf("invalid metrics port %q: got %d, %v", raw, port, err)
		}
	}
}

func TestServiceTenantLimitFlags(t *testing.T) {
	oldArgs, oldFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = oldArgs, oldFlags })
	t.Setenv("MISOKUBE_SERVICE_TENANT_FLOW_LIMIT", "123")
	t.Setenv("MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT", "456")
	for _, tc := range []struct {
		args                []string
		flows, reservations string
	}{
		{nil, "123", "456"},
		{[]string{"--service-tenant-flow-limit=234", "--service-tenant-reservation-limit=567"}, "234", "567"},
	} {
		os.Args = append([]string{"daemon"}, tc.args...)
		flag.CommandLine = flag.NewFlagSet("daemon", flag.ContinueOnError)
		cfg := parseConfig()
		if cfg.serviceTenantFlowLimit != tc.flows || cfg.serviceTenantReservationLimit != tc.reservations {
			t.Fatalf("args %v: got limits %q and %q", tc.args, cfg.serviceTenantFlowLimit, cfg.serviceTenantReservationLimit)
		}
	}
}

func TestServiceTenantLimitsAtStartup(t *testing.T) {
	t.Cleanup(func() {
		if err := (config{kubeProxyMode: "none"}).configureServiceProxy(); err != nil {
			t.Fatal(err)
		}
	})
	for _, tc := range []struct {
		mode, flows, reservations string
		valid                     bool
	}{
		{"none", "", "", true},
		{"none", "1", "1", true},
		{"none", "65535", "131071", true},
		{"none", "16385", "", false},
		{"none", "", "8191", false},
		{"none", "0", "1", false},
		{"none", "1", "0", false},
		{"none", "65536", "131071", false},
		{"none", "1", "131072", false},
		{"none", "3", "2", false},
		{"none", "4294967297", "2", false},
		{"none", "1", "-1", false},
		{"none", "bad", "", false},
		{"iptables", "bad", "bad", true},
		{"nftables", "3", "2", true},
		{"auto", "0", "0", true},
		{"", "1", "0", true},
		{"ipvs", "", "", false},
	} {
		cfg := config{kubeProxyMode: tc.mode, serviceTenantFlowLimit: tc.flows, serviceTenantReservationLimit: tc.reservations}
		if err := cfg.configureServiceProxy(); (err == nil) != tc.valid {
			t.Errorf("mode %q limits %q/%q valid=%t: %v", tc.mode, tc.flows, tc.reservations, tc.valid, err)
		}
	}
}
