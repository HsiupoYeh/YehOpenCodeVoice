package tunnel

import (
	"net"
	"strconv"
	"strings"
)

// proxyV1Header builds an HAProxy PROXY v1 header carrying the visitor's
// address to the local voice gateway. It returns "" unless the configured
// target is a loopback address (the gateway always listens on loopback), so
// arbitrary upstreams never receive a stray header.
func proxyV1Header(peer, target string) string {
	dstHost, dstPortStr, err := net.SplitHostPort(strings.TrimSpace(target))
	if err != nil {
		return ""
	}
	dstIP := net.ParseIP(dstHost)
	if dstIP == nil && strings.EqualFold(dstHost, "localhost") {
		dstIP = net.ParseIP("127.0.0.1")
	}
	if dstIP == nil || !dstIP.IsLoopback() {
		return ""
	}
	dstPort, err := strconv.Atoi(dstPortStr)
	if err != nil || dstPort < 0 || dstPort > 65535 {
		return ""
	}
	srcIP, srcPort := parsePeerAddr(peer)
	if srcIP == nil {
		return ""
	}
	family := ""
	switch {
	case srcIP.To4() != nil && dstIP.To4() != nil:
		family = "TCP4"
	case srcIP.To4() == nil && dstIP.To4() == nil:
		family = "TCP6"
	default:
		return ""
	}
	return "PROXY " + family + " " + srcIP.String() + " " + dstIP.String() + " " +
		strconv.Itoa(srcPort) + " " + strconv.Itoa(dstPort) + "\r\n"
}

func parsePeerAddr(peer string) (net.IP, int) {
	peer = strings.TrimSpace(peer)
	if peer == "" {
		return nil, 0
	}
	if host, portStr, err := net.SplitHostPort(peer); err == nil {
		ip := net.ParseIP(host)
		port, perr := strconv.Atoi(portStr)
		if ip != nil && perr == nil && port >= 0 && port <= 65535 {
			return ip, port
		}
		return nil, 0
	}
	if ip := net.ParseIP(peer); ip != nil {
		return ip, 0
	}
	return nil, 0
}
