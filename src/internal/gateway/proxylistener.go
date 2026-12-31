package gateway

import (
	"bufio"
	"net"
	"strconv"
	"strings"
	"time"
)

// proxyProtocolListener accepts connections from the local OpenTunnel runner,
// which prefixes each forwarded visitor connection with one HAProxy PROXY v1
// line so the gateway can see the visitor's real IP instead of 127.0.0.1.
// Direct local connections (without the prefix) still work unchanged.
type proxyProtocolListener struct {
	net.Listener
}

func (l *proxyProtocolListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	pc := &proxyConn{Conn: c, br: bufio.NewReaderSize(c, 4096)}
	pc.detect()
	return pc, nil
}

type proxyConn struct {
	net.Conn
	br     *bufio.Reader
	remote net.Addr
}

func (c *proxyConn) Read(p []byte) (int, error) {
	return c.br.Read(p)
}

func (c *proxyConn) RemoteAddr() net.Addr {
	if c.remote != nil {
		return c.remote
	}
	return c.Conn.RemoteAddr()
}

// detect peeks at the first bytes. Only a well-formed PROXY v1 header is
// consumed; anything else stays buffered for net/http.
func (c *proxyConn) detect() {
	_ = c.Conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	defer func() { _ = c.Conn.SetReadDeadline(time.Time{}) }()
	prefix, err := c.br.Peek(6)
	if err != nil || string(prefix) != "PROXY " {
		return
	}
	line, err := c.br.ReadString('\n')
	if err != nil || len(line) > 256 {
		return
	}
	fields := strings.Fields(line)
	// "PROXY TCP4 srcIP dstIP srcPort dstPort" (5 fields after splitting the
	// leading token, since Fields removes the space after PROXY).
	if len(fields) != 6 || (fields[1] != "TCP4" && fields[1] != "TCP6") {
		return
	}
	ip := net.ParseIP(fields[2])
	port, perr := strconv.Atoi(fields[4])
	if ip == nil || perr != nil || port < 0 || port > 65535 {
		return
	}
	c.remote = &net.TCPAddr{IP: ip, Port: port}
}
