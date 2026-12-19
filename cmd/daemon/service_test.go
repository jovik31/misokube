package main

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func TestParseServiceCIDR(t *testing.T) {
	node := netip.MustParsePrefix("10.244.1.0/24")
	for _, tt := range []struct {
		name    string
		value   string
		cluster string
		want    netip.Prefix
		wantErr bool
	}{
		{name: "empty", wantErr: true},
		{name: "IPv4", value: "10.96.3.4/12", want: netip.MustParsePrefix("10.96.0.0/12")},
		{name: "IPv6", value: "fd00::/96", wantErr: true},
		{name: "invalid", value: "10.96.0.1", wantErr: true},
		{name: "default route", value: "0.0.0.0/0", wantErr: true},
		{name: "local overlap", value: "10.244.0.0/16", wantErr: true},
		{name: "cluster overlap", value: "10.244.2.0/24", cluster: "10.244.0.0/16", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prefix, err := parseServiceCIDR(tt.value, tt.cluster, node)
			if (err != nil) != tt.wantErr || prefix != tt.want {
				t.Fatalf("parseServiceCIDR() = (%s, %v), want (%s, error=%t)", prefix, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestResolveServiceCIDR(t *testing.T) {
	node := netip.MustParsePrefix("10.244.1.0/24")
	for _, tt := range []struct {
		name      string
		cidrs     []string
		override  string
		want      string
		wantError string
	}{
		{name: "discover IPv4", cidrs: []string{"10.96.0.0/16"}, want: "10.96.0.0/16"},
		{name: "discover IPv4 alongside IPv6", cidrs: []string{"fd00::/108", "10.96.0.0/16"}, want: "10.96.0.0/16"},
		{name: "explicit override", override: "10.100.0.0/16", want: "10.100.0.0/16"},
		{name: "missing ServiceCIDR", wantError: "--service-cidr"},
		{name: "IPv6 only", cidrs: []string{"fd00::/108"}, wantError: "no IPv4 range"},
		{name: "overlapping advertised range", cidrs: []string{"10.244.0.0/16"}, wantError: "overlaps node Pod CIDR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var objects []runtime.Object
			if tt.cidrs != nil {
				objects = append(objects, &networkingv1.ServiceCIDR{
					ObjectMeta: metav1.ObjectMeta{Name: "kubernetes"},
					Spec:       networkingv1.ServiceCIDRSpec{CIDRs: tt.cidrs},
				})
			}
			client := fake.NewSimpleClientset(objects...)
			got, err := resolveServiceCIDR(context.Background(), client.NetworkingV1().ServiceCIDRs(),
				tt.override, "10.244.0.0/16", node)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("resolveServiceCIDR() error = %v, want %q", err, tt.wantError)
				}
				return
			}
			if err != nil || got != netip.MustParsePrefix(tt.want) {
				t.Fatalf("resolveServiceCIDR() = (%v, %v), want (%s, nil)", got, err, tt.want)
			}
			if tt.override != "" && len(client.Actions()) != 0 {
				t.Fatalf("explicit override unexpectedly queried the Kubernetes API: %v", client.Actions())
			}
		})
	}
}
