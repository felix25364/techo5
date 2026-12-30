package streaming

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
)

const soloistChain = "TECHO5-SOLOIST"

var soloistTables = []string{"iptables-legacy", "ip6tables-legacy"}

func clearSoloistFirewall() {
	for _, tool := range soloistTables {
		for range 4 {
			if iptables(tool, "-D", "INPUT", "-j", soloistChain) != nil {
				break
			}
		}
		_ = iptables(tool, "-F", soloistChain)
		_ = iptables(tool, "-X", soloistChain)
	}
}

// Use the same Wi-Fi interface and legacy tools as techo5-firewall. Add the
// per-listener chain ahead of the normal Wi-Fi rules. The chain returns for
// all unrelated traffic, and restricts this listener even on an image whose
// base firewall leaves other interfaces open.
func openSoloistFirewall(port int) (func(), error) {
	if port <= 1023 || port > 65535 {
		return nil, errors.New("invalid Soloist ZeroConf port")
	}
	iface, err := net.InterfaceByName("wlan0")
	if err != nil {
		return nil, errors.New("Soloist ZeroConf requires the Wi-Fi interface")
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, errors.New("cannot read the Wi-Fi subnets for Soloist")
	}
	var prefixes [2][]string
	for _, addr := range addrs {
		ip, subnet, err := net.ParseCIDR(addr.String())
		if err != nil || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		ones, _ := subnet.Mask.Size()
		if ones == 0 {
			continue
		}
		if ip.To4() != nil {
			prefixes[0] = append(prefixes[0], subnet.String())
		} else {
			prefixes[1] = append(prefixes[1], subnet.String())
		}
	}
	if len(prefixes[0])+len(prefixes[1]) == 0 {
		return nil, errors.New("no on-link Wi-Fi subnet for Soloist")
	}
	return installSoloistFirewall(iface.Name, prefixes, port)
}

func installSoloistFirewall(iface string, prefixes [2][]string, port int) (func(), error) {
	clearSoloistFirewall()
	var installed []string
	cleanup := func() {
		for _, tool := range installed {
			if iptables(tool, "-C", "INPUT", "-j", soloistChain) == nil {
				if err := iptables(tool, "-D", "INPUT", "-j", soloistChain); err != nil {
					slog.Warn("streaming: removing the Soloist firewall jump failed", "tool", tool, "err", err)
				}
			}
			_ = iptables(tool, "-F", soloistChain)
			_ = iptables(tool, "-X", soloistChain)
		}
	}
	match := []string{"-p", "tcp", "--dport", strconv.Itoa(port)}
	for family, tool := range soloistTables {
		if family == 1 {
			if _, err := os.Stat("/proc/sys/net/ipv6"); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		if err := iptables(tool, "-N", soloistChain); err != nil {
			cleanup()
			return nil, fmt.Errorf("create Soloist firewall chain: %w", err)
		}
		installed = append(installed, tool)
		add := func(rule ...string) error {
			return iptables(tool, append(append([]string{"-A", soloistChain}, match...), rule...)...)
		}
		err := add("-i", "lo", "-j", "ACCEPT")
		for _, prefix := range prefixes[family] {
			if err == nil {
				err = add("-i", iface, "-s", prefix, "-j", "ACCEPT")
			}
		}
		if err == nil {
			err = add("-j", "DROP")
		}
		if err == nil {
			err = iptables(tool, "-I", "INPUT", "1", "-j", soloistChain)
		}
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("restrict the Soloist ZeroConf listener: %w", err)
		}
	}
	return cleanup, nil
}
