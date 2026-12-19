package cniserver

import (
	"context"
	"errors"
	"testing"
)

func TestNewValidatesDependencies(t *testing.T) {
	auth := testAuthority(nodeWithTenants(t, "node-a", "tenant-a"))
	network := &fakePodNetwork{}
	for _, test := range []struct {
		name   string
		modify func(*Authority)
	}{
		{"core client", func(a *Authority) { a.Core = nil }},
		{"tenant client", func(a *Authority) { a.Tenants = nil }},
		{"registration", func(a *Authority) { a.NodeUID = "" }},
		{"policy readiness", func(a *Authority) { a.AttachmentEpoch = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			incomplete := auth
			test.modify(&incomplete)
			if _, err := New("socket", "node-a", incomplete, network, ""); err == nil {
				t.Fatal("accepted incomplete attachment authority")
			}
		})
	}
	if _, err := New("", "node-a", auth, network, ""); err == nil {
		t.Fatal("accepted empty socket")
	}
	if _, err := New("socket", "", auth, network, ""); err == nil {
		t.Fatal("accepted empty Node name")
	}
	if _, err := New("socket", "node-a", auth, nil, ""); err == nil {
		t.Fatal("accepted nil network")
	}
}

func TestNewUsesFallbackCNIVersion(t *testing.T) {
	server, err := New(
		"/tmp/misokube.sock",
		"node-a",
		testAuthority(nodeWithTenants(t, "node-a", "tenant-a")),
		&fakePodNetwork{},
		"",
	)
	if err != nil {
		t.Fatal(err)
	}

	if server.defaultCNIVersion != fallbackCNIVersion {
		t.Fatalf(
			"got default CNI version %q, want %q",
			server.defaultCNIVersion,
			fallbackCNIVersion,
		)
	}
}

func TestRunRejectsCancelledContext(t *testing.T) {
	server, err := New(
		"/tmp/misokube.sock",
		"node-a",
		testAuthority(nodeWithTenants(t, "node-a", "tenant-a")),
		&fakePodNetwork{},
		"1.1.0",
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(
		context.Background(),
	)
	cancel()

	if err := server.Run(ctx); !errors.Is(
		err,
		context.Canceled,
	) {
		t.Fatalf(
			"got %v, want context.Canceled",
			err,
		)
	}
}
