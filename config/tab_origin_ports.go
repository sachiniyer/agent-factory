package config

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
)

// MaxTabOriginPorts bounds the pool so a typo like "1-65535" cannot make the
// daemon willing to bind most of the machine's ports.
const MaxTabOriginPorts = 256

// TabOriginPortsOff is the value of network.tab_origin_ports that turns the pool
// off (#8944). An unset key means the default pool (DefaultTabOriginPorts); a
// key a file sets to "" also means off, as it did before the default existed
// (normalizeTabOriginPortsPresence).
const TabOriginPortsOff = "off"

// Default pool (#8944): DefaultTabOriginPortsSize ports, in one of
// defaultTabOriginSlots slots from defaultTabOriginBase, picked by the AF home.
// 20000-24799 stays clear of 9100 (printers, node_exporter), the common dev
// server ports, MongoDB (27017), the Kubernetes NodePort range (30000-32767) and
// every OS's ephemeral range (Linux from 32768, macOS and Windows from 49152).
// Skipping a taken port protects af, not a program that starts later and finds
// af on its port, so the range avoids well-known ones up front.
const (
	DefaultTabOriginPortsSize = 32
	defaultTabOriginBase      = 20000
	defaultTabOriginSlots     = 150
)

// DefaultTabOriginPorts is the pool a daemon whose network.tab_origin_ports is
// unset uses: a range derived from its AF home, so it is the same after every
// restart and two homes on one machine almost never share one. A port another
// program holds is skipped when a tab asks for one (it is never bound early).
func DefaultTabOriginPorts(afHome string) []int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(afHome))
	lo := defaultTabOriginBase + int(h.Sum32()%defaultTabOriginSlots)*DefaultTabOriginPortsSize
	ports := make([]int, DefaultTabOriginPortsSize)
	for i := range ports {
		ports[i] = lo + i
	}
	return ports
}

// ParseTabOriginPorts expands network.tab_origin_ports ("9100-9119",
// "9100,9105-9107") into its ports, ascending and de-duplicated. "off" and the
// empty string yield no ports; which of "" and unset means the default pool is
// the caller's to decide (the daemon's tabOriginPool). Ports below 1024 are
// refused: the pool is for unprivileged loopback listeners.
func ParseTabOriginPorts(spec string) ([]int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.EqualFold(spec, TabOriginPortsOff) {
		return nil, nil
	}
	seen := map[int]bool{}
	var ports []int
	add := func(p int) error {
		if p < 1024 || p > 65535 {
			return fmt.Errorf("network.tab_origin_ports: port %d is outside 1024-65535", p)
		}
		if !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
		if len(ports) > MaxTabOriginPorts {
			return fmt.Errorf("network.tab_origin_ports: more than %d ports; narrow the pool", MaxTabOriginPorts)
		}
		return nil
	}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil {
			return nil, fmt.Errorf("network.tab_origin_ports: %q is not a port or range (use e.g. 9100-9119)", part)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil || b < a {
				return nil, fmt.Errorf("network.tab_origin_ports: %q is not a valid ascending range", part)
			}
		}
		if b-a >= MaxTabOriginPorts {
			return nil, fmt.Errorf("network.tab_origin_ports: range %q exceeds %d ports; narrow the pool", part, MaxTabOriginPorts)
		}
		for p := a; p <= b; p++ {
			if err := add(p); err != nil {
				return nil, err
			}
		}
	}
	sortInts(ports)
	return ports, nil
}

func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j-1] > a[j]; j-- {
			a[j-1], a[j] = a[j], a[j-1]
		}
	}
}

// validateTabOriginPorts is the settable-key validator for the pool.
func validateTabOriginPorts(_, v string) error {
	_, err := ParseTabOriginPorts(v)
	return err
}

// normalizeTabOriginPortsPresence keeps a file that sets network.tab_origin_ports
// (under any of its spellings) to "" meaning off, as `af config set
// network.tab_origin_ports ""` documented before the default pool (#8944): such a
// key loads as TabOriginPortsOff, and only an absent key means the default.
func normalizeTabOriginPortsPresence(cfg *Config, shape map[string]any) {
	if cfg == nil || strings.TrimSpace(cfg.TabOriginPorts) != "" {
		return
	}
	alias, ok := configAliasForCanonical("network.tab_origin_ports")
	if !ok {
		return
	}
	// The spelling the loader took the value from: a grouped leaf wins over the
	// flat one (applyGroupedConfigAliases), so it is checked first.
	_, value, present := aliasGroupedLeaf(shape, alias)
	if !present {
		value, present = shape[alias.legacy]
	}
	if s, isString := value.(string); present && isString && strings.TrimSpace(s) == "" {
		cfg.TabOriginPorts = TabOriginPortsOff
	}
}
