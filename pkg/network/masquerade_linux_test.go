//go:build linux

package network

import (
	"errors"
	"net/netip"
	"reflect"
	"testing"
)

func TestEnsureIPv4Masquerade(t *testing.T) {
	oldNewIPv4IPTables := newIPv4IPTables
	defer func() { newIPv4IPTables = oldNewIPv4IPTables }()

	fake := &fakeMasqueradeRules{}
	newIPv4IPTables = func() (masqueradeRules, error) {
		return fake, nil
	}

	if err := NewLinux().EnsureIPv4Masquerade(
		netip.MustParsePrefix("10.244.0.0/16"),
	); err != nil {
		t.Fatal(err)
	}

	if fake.appends != 1 || fake.deletes != 0 {
		t.Fatalf("expected one append, got %+v", fake)
	}
	if fake.table != "nat" {
		t.Fatalf("table = %q, want %q", fake.table, "nat")
	}
	if fake.chain != "POSTROUTING" {
		t.Fatalf("chain = %q, want %q", fake.chain, "POSTROUTING")
	}

	want := []string{
		"-s", "10.244.0.0/16",
		"!", "-d", "10.244.0.0/16",
		"-m", "comment", "--comment", "misokube-pod-egress",
		"-j", "MASQUERADE",
	}
	if !reflect.DeepEqual(fake.rulespec, want) {
		t.Fatalf("rulespec = %v, want %v", fake.rulespec, want)
	}
}

func TestRemoveIPv4Masquerade(t *testing.T) {
	old := newIPv4IPTables
	defer func() { newIPv4IPTables = old }()
	fake := &fakeMasqueradeRules{}
	newIPv4IPTables = func() (masqueradeRules, error) { return fake, nil }

	// A repeated cleanup must still use DeleteIfExists for the exact tagged
	// rule installed by the older agent, even with host bits in the CIDR.
	want := []string{
		"-s", "10.32.0.0/12", "!", "-d", "10.32.0.0/12",
		"-m", "comment", "--comment", "misokube-pod-egress",
		"-j", "MASQUERADE",
	}
	for i := 1; i <= 2; i++ {
		if err := NewLinux().RemoveIPv4Masquerade(netip.MustParsePrefix("10.42.7.1/12")); err != nil {
			t.Fatal(err)
		}
		if fake.appends != 0 || fake.deletes != i || fake.table != "nat" ||
			fake.chain != "POSTROUTING" || !reflect.DeepEqual(fake.rulespec, want) {
			t.Fatalf("unexpected masquerade cleanup: %+v", fake)
		}
	}
}

func TestEnsureIPv4MasqueradeMasksPrefix(t *testing.T) {
	oldNewIPv4IPTables := newIPv4IPTables
	defer func() { newIPv4IPTables = oldNewIPv4IPTables }()

	fake := &fakeMasqueradeRules{}
	newIPv4IPTables = func() (masqueradeRules, error) {
		return fake, nil
	}

	if err := NewLinux().EnsureIPv4Masquerade(
		netip.PrefixFrom(netip.MustParseAddr("10.244.4.12"), 16),
	); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"-s", "10.244.0.0/16",
		"!", "-d", "10.244.0.0/16",
		"-m", "comment", "--comment", "misokube-pod-egress",
		"-j", "MASQUERADE",
	}
	if !reflect.DeepEqual(fake.rulespec, want) {
		t.Fatalf("rulespec = %v, want %v", fake.rulespec, want)
	}
}

func TestEnsureIPv4MasqueradeRejectsInvalidPrefix(t *testing.T) {
	tests := []struct {
		name   string
		prefix netip.Prefix
	}{
		{
			name:   "invalid",
			prefix: netip.Prefix{},
		},
		{
			name:   "IPv6",
			prefix: netip.MustParsePrefix("fd00::/64"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := newIPv4IPTables
			defer func() { newIPv4IPTables = old }()
			newIPv4IPTables = func() (masqueradeRules, error) {
				t.Fatal("invalid CIDR opened iptables")
				return nil, nil
			}
			if err := NewLinux().EnsureIPv4Masquerade(tt.prefix); err == nil {
				t.Fatal("expected error")
			}
			if err := NewLinux().RemoveIPv4Masquerade(tt.prefix); err == nil {
				t.Fatal("accepted invalid removal CIDR")
			}
		})
	}
}

func TestEnsureIPv4MasqueradeReturnsHandleError(t *testing.T) {
	oldNewIPv4IPTables := newIPv4IPTables
	defer func() { newIPv4IPTables = oldNewIPv4IPTables }()

	want := errors.New("iptables unavailable")
	newIPv4IPTables = func() (masqueradeRules, error) {
		return nil, want
	}

	err := NewLinux().EnsureIPv4Masquerade(
		netip.MustParsePrefix("10.244.0.0/16"),
	)
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want wrapped handle error", err)
	}
	err = NewLinux().RemoveIPv4Masquerade(netip.MustParsePrefix("10.244.0.0/16"))
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want wrapped removal handle error", err)
	}
}

func TestEnsureIPv4MasqueradeReturnsAppendError(t *testing.T) {
	oldNewIPv4IPTables := newIPv4IPTables
	defer func() { newIPv4IPTables = oldNewIPv4IPTables }()

	want := errors.New("append failed")
	fake := &fakeMasqueradeRules{err: want}
	newIPv4IPTables = func() (masqueradeRules, error) {
		return fake, nil
	}

	err := NewLinux().EnsureIPv4Masquerade(
		netip.MustParsePrefix("10.244.0.0/16"),
	)
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want wrapped append error", err)
	}
}

func TestRemoveIPv4MasqueradeReturnsDeleteError(t *testing.T) {
	old := newIPv4IPTables
	defer func() { newIPv4IPTables = old }()
	want := errors.New("delete failed")
	fake := &fakeMasqueradeRules{err: want}
	newIPv4IPTables = func() (masqueradeRules, error) { return fake, nil }
	err := NewLinux().RemoveIPv4Masquerade(netip.MustParsePrefix("10.244.0.0/16"))
	if !errors.Is(err, want) || fake.deletes != 1 || fake.appends != 0 {
		t.Fatalf("expected one failed delete: %+v, %v", fake, err)
	}
}

type fakeMasqueradeRules struct {
	table    string
	chain    string
	rulespec []string
	appends  int
	deletes  int
	err      error
}

func (f *fakeMasqueradeRules) AppendUnique(table, chain string, rulespec ...string) error {
	f.appends++
	return f.record(table, chain, rulespec)
}

func (f *fakeMasqueradeRules) DeleteIfExists(table, chain string, rulespec ...string) error {
	f.deletes++
	return f.record(table, chain, rulespec)
}

func (f *fakeMasqueradeRules) record(table, chain string, rulespec []string) error {
	f.table = table
	f.chain = chain
	f.rulespec = append([]string(nil), rulespec...)
	return f.err
}
