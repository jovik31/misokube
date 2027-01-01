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
