package proxy

import (
	"net"
	"net/netip"
	"strings"
)

// Matcher decides whether a destination host should use the upstream proxy.
// Returning true routes traffic through upstream; false sends it direct.
type Matcher interface {
	ShouldProxy(host string) (bool, error)
}

// DomainMatcher evaluates hosts and IP addresses using PAC precedence:
// 1. noProxy CIDRs/domains always return false (DIRECT)
// 2. custom and gfwlist CIDRs/domains return true (upstream proxy)
// 3. all other hosts return false (DIRECT)
type DomainMatcher struct {
	noProxy      map[string]struct{}
	proxy        map[string]struct{}
	noProxyCIDRs []netip.Prefix
	proxyCIDRs   []netip.Prefix
}

// NewDomainMatcher builds a domain matcher from PAC domain lists.
func NewDomainMatcher(noProxyDomains, customDomains, gfwlistDomains []string) *DomainMatcher {
	return NewRuleMatcher(noProxyDomains, customDomains, gfwlistDomains, nil, nil, nil)
}

// NewRuleMatcher builds a matcher from both domain/TLD lists and IP/CIDR prefixes.
func NewRuleMatcher(
	noProxyDomains, customDomains, gfwlistDomains []string,
	noProxyCIDRs, customCIDRs, gfwlistCIDRs []netip.Prefix,
) *DomainMatcher {
	noProxySet := make(map[string]struct{}, len(noProxyDomains))
	for _, d := range noProxyDomains {
		if norm := normalizeMatchDomain(d); norm != "" {
			noProxySet[norm] = struct{}{}
		}
	}

	proxySet := make(map[string]struct{}, len(customDomains)+len(gfwlistDomains))
	for _, d := range customDomains {
		if norm := normalizeMatchDomain(d); norm != "" {
			proxySet[norm] = struct{}{}
		}
	}
	for _, d := range gfwlistDomains {
		if norm := normalizeMatchDomain(d); norm != "" {
			proxySet[norm] = struct{}{}
		}
	}

	var proxyPrefixes []netip.Prefix
	if len(customCIDRs)+len(gfwlistCIDRs) > 0 {
		proxyPrefixes = make([]netip.Prefix, 0, len(customCIDRs)+len(gfwlistCIDRs))
		proxyPrefixes = append(proxyPrefixes, customCIDRs...)
		proxyPrefixes = append(proxyPrefixes, gfwlistCIDRs...)
	}

	return &DomainMatcher{
		noProxy:      noProxySet,
		proxy:        proxySet,
		noProxyCIDRs: append([]netip.Prefix(nil), noProxyCIDRs...),
		proxyCIDRs:   proxyPrefixes,
	}
}

// Match returns true if host or IP matches the proxy rules (and is not excluded by noProxy).
func (m *DomainMatcher) Match(host string) bool {
	if m == nil {
		return false
	}
	h := extractHost(host)
	if h == "" {
		return false
	}

	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		if matchPrefixSlice(m.noProxyCIDRs, addr) {
			return false
		}
		return matchPrefixSlice(m.proxyCIDRs, addr)
	}

	if matchSuffixSet(m.noProxy, h) {
		return false
	}
	return matchSuffixSet(m.proxy, h)
}

func matchPrefixSlice(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func normalizeMatchDomain(d string) string {
	return strings.Trim(strings.ToLower(strings.TrimSpace(d)), ".")
}

func extractHost(hostport string) string {
	s := strings.TrimSpace(hostport)
	if s == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	return strings.TrimSuffix(strings.ToLower(s), ".")
}

func matchSuffixSet(set map[string]struct{}, host string) bool {
	if len(set) == 0 {
		return false
	}
	cur := host
	for {
		if _, ok := set[cur]; ok {
			return true
		}
		idx := strings.IndexByte(cur, '.')
		if idx < 0 {
			return false
		}
		cur = cur[idx+1:]
		if cur == "" {
			return false
		}
	}
}
