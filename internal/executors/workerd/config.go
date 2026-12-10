package workerd

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
)

// NetworkPolicy controls outbound network reachability from agent isolates.
type NetworkPolicy struct {
	// AllowAny permits public, private, and loopback addresses (useful for local dev/tests).
	AllowAny bool
	// AllowCIDRs permits specific private/local IP addresses or CIDRs alongside public internet.
	AllowCIDRs []string
}

func allowedNetworks(policy NetworkPolicy) ([]string, error) {
	if policy.AllowAny {
		return []string{"public", "private", "local"}, nil
	}
	out := []string{"public"}
	for _, raw := range policy.AllowCIDRs {
		norm, err := normalizeCIDR(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, norm)
	}
	return out, nil
}

func normalizeCIDR(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "/") {
		p, err := netip.ParsePrefix(trimmed)
		if err != nil {
			return "", fmt.Errorf("invalid CIDR %q: %w", raw, err)
		}
		return p.Masked().String(), nil
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid IP address %q: %w", raw, err)
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()).String(), nil
}

func renderCapnpConfig(policy NetworkPolicy, token, compatDate string, loadConcurrency int) (string, error) {
	nets, err := allowedNetworks(policy)
	if err != nil {
		return "", err
	}
	quotedNets := make([]string, len(nets))
	for i, n := range nets {
		b, _ := json.Marshal(n)
		quotedNets[i] = string(b)
	}
	qToken, _ := json.Marshal(token)
	qCompat, _ := json.Marshal(compatDate)
	qConc, _ := json.Marshal(fmt.Sprintf("%d", loadConcurrency))

	return fmt.Sprintf(`using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "host", worker = .host),
    (name = "internet", network = (allow = [%s], deny = [], tlsOptions = (trustBrowserCas = true))),
  ],
  sockets = [(name = "engine", address = "127.0.0.1:0", http = (), service = "host")],
);

const host :Workerd.Worker = (
  modules = [
    (name = "host.js", esModule = embed "host.js"),
    (name = "shim.txt", text = embed "shim.js"),
  ],
  compatibilityDate = %s,
  bindings = [
    (name = "LOADER", workerLoader = (id = "agents")),
    (name = "NET", service = "internet"),
    (name = "TOKEN", text = %s),
    (name = "COMPATIBILITY_DATE", text = %s),
    (name = "LOAD_CONCURRENCY", text = %s),
  ],
  globalOutbound = "internet",
);
`, strings.Join(quotedNets, ", "), qCompat, qToken, qCompat, qConc), nil
}
