package tunnel

import (
	"encoding/binary"
	"encoding/json"
	"strings"
)

const (
	defaultAPI            = "https://opentunnel.xyz"
	subprotocol           = "opentunnel"
	maxConns              = 256
	maxPayloadSize        = 32 * 1024
	outboundQueueSize     = 256
	inboundQueueSize      = 64
	stalledChannelTimeout = 5_000 // milliseconds
	heartbeatFallbackMS   = 15_000
	idleTimeoutFallbackMS = 45_000
	connectTimeoutMS      = 10_000
	reconnectMinMS        = 250
	reconnectMaxMS        = 30_000
)

type TunnelInfo struct {
	ID            string `json:"id"`
	Hostname      string `json:"hostname"`
	State         string `json:"state"`
	CertificateID string `json:"certificateId,omitempty"`
}

type CreateTunnelResponse struct {
	Tunnel TunnelInfo `json:"tunnel"`
	Token  string     `json:"token"`
}

type CertificateInfo struct {
	ID    string           `json:"id"`
	State CertificateState `json:"state"`
}

type CertificateState struct {
	Type        string `json:"type"`
	Token       string `json:"token"`
	Key         string `json:"key"`
	Certificate string `json:"certificate"`
	Chain       string `json:"chain"`
	Expiry      string `json:"expiry"`
	Reason      string `json:"reason"`
}

// serverMessage covers every known server control message. Unknown message
// types are ignored, as required by the versioned protocol.
type serverMessage struct {
	Type          string   `json:"type"`
	Session       string   `json:"session"`
	Routes        []string `json:"routes"`
	HeartbeatMS   int64    `json:"heartbeat_ms"`
	IdleTimeoutMS int64    `json:"idle_timeout_ms"`
	Code          string   `json:"code"`
	Conn          uint32   `json:"conn"`
	Peer          string   `json:"peer"`
	SNI           string   `json:"sni"`
	ALPN          string   `json:"alpn"`
	TimeSent      uint64   `json:"time_sent"`
	Reason        string   `json:"reason"`
}

type clientInfo struct {
	Version  string `json:"version"`
	MaxConns uint32 `json:"max_conns"`
}

type attachMessage struct {
	Type      string     `json:"type"`
	Token     string     `json:"token"`
	Transport string     `json:"transport"`
	Routes    []string   `json:"routes"`
	Client    clientInfo `json:"client"`
}

type pingMessage struct {
	Type     string `json:"type"`
	TimeSent uint64 `json:"time_sent"`
}

type timeMessage struct {
	Type     string `json:"type"`
	TimeSent uint64 `json:"time_sent"`
}

type endMessage struct {
	Type string `json:"type"`
	Conn uint32 `json:"conn"`
}

type resetMessage struct {
	Type string `json:"type"`
	Conn uint32 `json:"conn"`
	Code string `json:"code"`
}

const (
	codeBadToken              = "bad_token"
	codeCertNotReady          = "cert_not_ready"
	codeUnknownRoute          = "unknown_route"
	codeTooManyConnections    = "too_many_connections"
	codeUpstreamConnectFailed = "upstream_connect_failed"
	codeUpstreamIOError       = "upstream_io_error"
)

func isFatalAttachError(code string) bool {
	return code == codeBadToken || code == codeCertNotReady
}

// encodeDataFrame builds the binary bridge frame: u32 big-endian connection
// ID followed by the TLS record bytes.
func encodeDataFrame(conn uint32, payload []byte) []byte {
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame[:4], conn)
	copy(frame[4:], payload)
	return frame
}

func decodeDataFrame(frame []byte) (uint32, []byte, bool) {
	if len(frame) < 4 {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(frame[:4]), frame[4:], true
}

// routeForSNI resolves a public SNI to the configured route label.
func routeForSNI(sni, hostname string) (string, bool) {
	sni = strings.ToLower(sni)
	hostname = strings.ToLower(hostname)
	if sni == hostname {
		return "@", true
	}
	suffix := "." + hostname
	if !strings.HasSuffix(sni, suffix) {
		return "", false
	}
	label := strings.TrimSuffix(sni, suffix)
	if !validLabel(label) {
		return "", false
	}
	return label, true
}

// decodeServerMessage returns nil for unknown message types so forward
// compatible additions are ignored.
func decodeServerMessage(text string) (*serverMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		return nil, err
	}
	kindRaw, ok := raw["type"]
	if !ok {
		return nil, nil
	}
	var kind string
	if err := json.Unmarshal(kindRaw, &kind); err != nil {
		return nil, nil
	}
	switch kind {
	case "attached", "attach_error", "open", "ping", "pong", "drain", "end", "reset":
	default:
		return nil, nil
	}
	var msg serverMessage
	if err := json.Unmarshal([]byte(text), &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}
