package servicepolicy

import (
	"fmt"
	"maps"
	"slices"
	"strconv"

	"sigs.k8s.io/knftables"
)

const (
	authorizeRequest    = "authorize_service_request"
	classifyDNAT        = "classify_dnat_drop"
	classifyVIP         = "classify_vip_drop"
	dropUnknownVIP      = "drop_unknown_vip"
	dropUngrantedVIP    = "drop_ungranted_vip"
	dropTenantMismatch  = "drop_tenant_mismatch"
	dropBackend         = "drop_unapproved_backend"
	dropDNAT            = "drop_unapproved_dnat"
	dropSourceLease     = "drop_source_lease"
	dropNoGeneration    = "drop_missing_generation"
	dropStaleGeneration = "drop_stale_generation"
	dropReplyGrant      = "drop_reply_grant"
	dropInterface       = "drop_service_interface"
	knownVIPs           = "observed_service_vips"
	ownedVIPs           = "tenant_service_vips"
	sourceTenants       = "source_tenant_checks"
)

// Each outcome has one counter in a stable chain. The policy transaction
// replaces the table, so these counters measure packets in the current snapshot.
func addDecisionChains(tx *knftables.Transaction) {
	for _, name := range []string{
		dropUnknownVIP, dropUngrantedVIP, dropTenantMismatch, dropBackend, dropDNAT,
		dropSourceLease, dropNoGeneration, dropStaleGeneration, dropReplyGrant, dropInterface,
	} {
		tx.Add(&knftables.Chain{Name: name})
		tx.Add(&knftables.Rule{Chain: name, Rule: "counter drop"})
	}
	tx.Add(&knftables.Chain{Name: classifyDNAT})
	tx.Add(&knftables.Chain{Name: classifyVIP})
}

// Install diagnostics after every caller/backend allow rule. The original
// verdict is a drop regardless of the ownership or catalog lookup result.
func (g *Guard) addDropAttribution(tx *knftables.Transaction, observed serviceObservations) {
	tx.Add(&knftables.Set{Name: knownVIPs, Type: "ipv4_addr"})
	for _, vip := range observed.vips {
		tx.Add(&knftables.Element{Set: knownVIPs, Key: []string{vip.String()}})
	}
	tx.Add(&knftables.Set{Name: ownedVIPs, Type: "ipv4_addr"})
	for _, tenant := range slices.Sorted(maps.Keys(observed.owned)) {
		for _, vip := range observed.owned[tenant] {
			tx.Add(&knftables.Element{Set: ownedVIPs, Key: []string{vip.String()}})
		}
	}
	tx.Add(&knftables.Map{Name: sourceTenants, Type: "iface_index . ipv4_addr : verdict"})
	for index, tenant := range slices.Sorted(maps.Keys(observed.sources)) {
		check, vips := fmt.Sprintf("check_tenant_%d", index), fmt.Sprintf("owned_vips_%d", index)
		tx.Add(&knftables.Set{Name: vips, Type: "ipv4_addr"})
		for _, vip := range observed.owned[tenant] {
			tx.Add(&knftables.Element{Set: vips, Key: []string{vip.String()}})
		}
		tx.Add(&knftables.Chain{Name: check})
		tx.Add(&knftables.Rule{Chain: check, Rule: "ct original ip daddr != @" + vips + " goto " + dropTenantMismatch})
		for _, source := range observed.sources[tenant] {
			tx.Add(&knftables.Element{Map: sourceTenants,
				Key: []string{strconv.Itoa(source.IfIndex), source.IP.String()}, Value: []string{"jump " + check}})
		}
	}
	tx.Add(&knftables.Rule{Chain: classifyDNAT, Rule: "ct original ip daddr @" + ownedVIPs + " iif . ip saddr vmap @" + sourceTenants})
	tx.Add(&knftables.Rule{Chain: classifyDNAT, Rule: "ct original ip daddr @" + knownVIPs + " goto " + dropUngrantedVIP})
	tx.Add(&knftables.Rule{Chain: classifyDNAT, Rule: fmt.Sprintf("ct original ip daddr %s goto %s", g.serviceCIDR, dropUnknownVIP)})
	tx.Add(&knftables.Rule{Chain: classifyDNAT, Rule: "goto " + dropDNAT})
	if g.selectBackends != nil {
		// TC leaves unauthorized requests untranslated. Attribute those
		// tenant mismatches just as we do for translated requests.
		tx.Add(&knftables.Rule{Chain: classifyVIP, Rule: "ct original ip daddr @" + ownedVIPs + " iif . ip saddr vmap @" + sourceTenants})
	}
	tx.Add(&knftables.Rule{Chain: classifyVIP, Rule: "ip daddr @" + knownVIPs + " goto " + dropUngrantedVIP})
	tx.Add(&knftables.Rule{Chain: classifyVIP, Rule: "ct original ip daddr @" + knownVIPs + " goto " + dropUngrantedVIP})
	tx.Add(&knftables.Rule{Chain: classifyVIP, Rule: "goto " + dropUnknownVIP})
}
