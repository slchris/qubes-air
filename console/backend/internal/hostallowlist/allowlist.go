// Package hostallowlist matches provider endpoint hosts against an explicit
// operator allowlist of DNS names, literal IP addresses and CIDR networks.
// Hostnames must be listed individually: a CIDR only matches an endpoint whose
// host is written as a literal IP address.
package hostallowlist

import (
	"fmt"
	"net/netip"
	"strings"
)

// Allowlist is an immutable set of permitted provider hosts.
type Allowlist struct {
	hosts    map[string]struct{}
	ips      map[netip.Addr]struct{}
	networks []netip.Prefix
}

// New parses and validates allowlist entries. An empty list is valid and
// permits no host.
func New(entries []string) (*Allowlist, error) {
	a := &Allowlist{
		hosts: make(map[string]struct{}),
		ips:   make(map[netip.Addr]struct{}),
	}
	for _, raw := range entries {
		if err := a.add(strings.TrimSpace(raw)); err != nil {
			return nil, err
		}
	}
	return a, nil
}

func (a *Allowlist) add(entry string) error {
	if entry == "" || strings.ContainsAny(entry, " \t\r\n") {
		return fmt.Errorf("host allowlist entry %q is empty or contains whitespace", entry)
	}
	if strings.Contains(entry, "/") {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return fmt.Errorf("host allowlist entry %q is not a valid IP network", entry)
		}
		a.networks = append(a.networks, prefix)
		return nil
	}
	if addr, err := netip.ParseAddr(entry); err == nil {
		a.ips[addr.Unmap()] = struct{}{}
		return nil
	}
	host := strings.ToLower(entry)
	if !validHostname(host) {
		return fmt.Errorf("host allowlist entry %q is not a valid hostname, IP address or network", entry)
	}
	if _, exists := a.hosts[host]; exists {
		return fmt.Errorf("host allowlist entry %q is listed more than once", entry)
	}
	a.hosts[host] = struct{}{}
	return nil
}

// ValidHostname reports whether host is a syntactically valid DNS hostname,
// including a single-label name such as "pve1".
func ValidHostname(host string) bool {
	return validHostname(strings.ToLower(host))
}

func validHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !validHostnameLabel(label) {
			return false
		}
	}
	// An all-numeric final label is not a valid DNS TLD; entries such as a
	// mistyped "192.168.1.300" must fail parsing instead of becoming a
	// hostname that can never match an endpoint.
	return !allDigits(labels[len(labels)-1])
}

func allDigits(label string) bool {
	for _, r := range label {
		if r < '0' || r > '9' {
			return false
		}
	}
	return label != ""
}

func validHostnameLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for _, r := range label {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// AllowsHost reports whether host is covered by the allowlist. A network entry
// only covers a host that is itself a literal IP address; a DNS name must be
// listed individually.
func (a *Allowlist) AllowsHost(host string) bool {
	if a == nil {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if _, ok := a.ips[addr]; ok {
			return true
		}
		for _, network := range a.networks {
			if network.Contains(addr) {
				return true
			}
		}
		return false
	}
	_, ok := a.hosts[strings.ToLower(host)]
	return ok
}
