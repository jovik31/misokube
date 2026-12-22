package servicepolicy

import (
	"slices"
	"testing"

	"github/misokube/pkg/tenantmeta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPolicyProfiles(t *testing.T) {
	type outputs struct{ directBlue, blueService, hostDNS, nativeEgress, syncerAPI bool }
	for _, tc := range []struct {
		name   string
		change func(f *dnsFixture)
		want   outputs
	}{
		{"native", func(f *dnsFixture) {}, outputs{directBlue: true, blueService: true, hostDNS: true, nativeEgress: true}},
		{"registered", func(f *dnsFixture) {
			f.namespaces[0].Annotations = map[string]string{tenantmeta.VClusterAnnotation: "blue"}
		}, outputs{directBlue: true, blueService: true}},
		{"registered-with-DNS", func(f *dnsFixture) {
			f.namespaces[0].Annotations = map[string]string{tenantmeta.VClusterAnnotation: "blue", tenantmeta.AllowHostDNSAnnotation: "true"}
		}, outputs{directBlue: true, blueService: true, hostDNS: true}},
		{"unmanaged", func(f *dnsFixture) { delete(f.namespaces[0].Labels, tenantmeta.NamespaceManagedLabel) }, outputs{}},
		{"mismatched-registration", func(f *dnsFixture) {
			f.namespaces[0].Annotations = map[string]string{tenantmeta.VClusterAnnotation: "red"}
		}, outputs{}},
		{"missing-tenant", func(f *dnsFixture) { f.tenants = f.tenants[1:] }, outputs{}},
		{"tenant-deleting", func(f *dnsFixture) { now := metav1.Now(); f.tenants[0].DeletionTimestamp = &now }, outputs{}},
		{"namespace-deleting", func(f *dnsFixture) { now := metav1.Now(); f.namespaces[0].DeletionTimestamp = &now }, outputs{}},
		{"reserved-metadata", func(f *dnsFixture) { f.pods[0].Labels = map[string]string{tenantmeta.PodTenantLabel: "blue"} }, outputs{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDNSFixture()
			f.pods[0].Spec.NodeName = "local"
			f.pods[1].Spec.NodeName = "local"
			f.pods[2].Spec.NodeName = "remote"
			tc.change(&f)
			blue := Source{IP: f.locals[0].IP, IfIndex: f.locals[0].IfIndex}
			red := Source{IP: f.locals[1].IP, IfIndex: f.locals[1].IfIndex}
			direct := directPodIdentities(policyInputs{nodeName: "local", pods: f.pods, namespaces: f.namespaces, tenants: f.tenants})
			if direct[red.IP] != "red" {
				t.Fatal("unrelated red client lost its direct identity")
			}
			got := outputs{}
			id := direct[blue.IP]
			if id != "" && id != "blue" {
				t.Fatalf("incorrect source tenant %s", id)
			}
			got.directBlue = id == "blue"
			for _, g := range f.compile() {
				if g.Tenant != "blue" || slices.Contains(g.Sources, red) {
					t.Fatal("unexpected Service ownership or source")
				}
				got.blueService = got.blueService || slices.Contains(g.Sources, blue)
			}
			for _, g := range f.compileDNS().Policies {
				if g.Tenant == "kube-system/kube-dns" {
					got.hostDNS = slices.Contains(g.Sources, blue)
				}
				if g.Tenant == "kube-system/coredns-to-apiserver" && slices.Contains(g.Sources, blue) {
					t.Fatal("ordinary client received the CoreDNS bootstrap grant")
				}
			}
			eg := compileEgress(f.tenants, f.namespaces, f.pods, f.locals, vclusterWorkloads{})
			got.nativeEgress = slices.Contains(eg.LegacyEgress, blue)
			for _, g := range eg.HostAPI {
				got.syncerAPI = got.syncerAPI || g.Source == blue
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
