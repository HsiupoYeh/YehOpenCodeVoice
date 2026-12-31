package tunnel

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Runner owns one tunnel identity and keeps its bridge connected until the
// context is canceled.
type Runner struct {
	cfg     Config
	paths   Paths
	logf    func(format string, args ...any)
	api     *API
	storage *Storage
	client  *Client
	tlsPtr  atomic.Pointer[tls.Config]
}

func NewRunner(cfg Config, paths Paths, logf func(format string, args ...any)) *Runner {
	api := NewAPI(cfg.APIBase)
	storage := NewStorage(paths.Data)
	r := &Runner{
		cfg:     cfg,
		paths:   paths,
		logf:    logf,
		api:     api,
		storage: storage,
	}
	r.client = &Client{API: api, Storage: storage, Logf: logf}
	return r
}

// Run provisions/loads the identity, publishes url.txt and connects the
// bridge. It returns nil after a clean shutdown or an error on fatal failure.
func (r *Runner) Run(ctx context.Context) error {
	if r.logf == nil {
		r.logf = func(string, ...any) {}
	}
	if err := EnsureDirs(r.paths); err != nil {
		return err
	}
	r.logf("OpenTunnel Client %s 啟動（profile=%s，route=%s → %s）", OpenTunnelVersion, r.cfg.Profile, r.cfg.Route, r.cfg.Target)

	identity, err := r.client.Ensure(ctx, r.cfg.Profile)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		r.logf("取得 OpenTunnel 身分失敗：%v", err)
		return err
	}
	r.logf("Tunnel ID：%s", identity.ID)
	r.logf("公開 URL：%s", PublicURL(r.cfg.Route, identity.Hostname))
	if err := r.installCertificate(identity); err != nil {
		r.logf("載入憑證失敗：%v", err)
		return err
	}
	if err := WriteURL(r.paths, r.cfg.Route, identity.Hostname); err != nil {
		r.logf("寫入 url.txt 失敗：%v", err)
	}

	go r.refreshCertificates(ctx, *identity)
	return r.supervise(ctx, identity)
}

func (r *Runner) installCertificate(identity *Identity) error {
	chain := identity.Certificate
	if identity.Chain != "" {
		chain += "\n" + identity.Chain
	}
	pair, err := tls.X509KeyPair([]byte(chain), []byte(identity.PrivateKey))
	if err != nil {
		return fmt.Errorf("解析 TLS 憑證或私鑰失敗: %w", err)
	}
	cfg := &tls.Config{
		Certificates: []tls.Certificate{pair},
		MinVersion:   tls.VersionTLS12,
	}
	r.tlsPtr.Store(cfg)
	return nil
}

func (r *Runner) refreshCertificates(ctx context.Context, identity Identity) {
	first := true
	for {
		if ctx.Err() != nil {
			return
		}
		if !first {
			wait := 12 * time.Hour
			if renewalDue(identity.CertificateExpiry) {
				wait = 60 * time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
		first = false

		info, err := r.api.Certificate(ctx, identity.Token, identity.ID)
		if err != nil {
			continue
		}
		if info.State.Type != "ready" || info.State.Certificate == "" || info.State.Certificate == identity.Certificate {
			continue
		}
		renewed := identity
		renewed.Certificate = info.State.Certificate
		renewed.Chain = info.State.Chain
		renewed.CertificateExpiry = info.State.Expiry
		if err := r.installCertificate(&renewed); err != nil {
			r.logf("忽略無法載入的更新憑證：%v", err)
			continue
		}
		if err := r.storage.Save(r.cfg.Profile, &renewed); err != nil {
			r.logf("儲存更新憑證失敗：%v", err)
		}
		identity = renewed
		r.logf("憑證已更新（到期：%s）", identity.CertificateExpiry)
	}
}

func bridgeBackoff(attempt int) time.Duration {
	shift := attempt
	if shift > 16 {
		shift = 16
	}
	base := int64(reconnectMinMS) << uint(shift)
	if base > reconnectMaxMS {
		base = reconnectMaxMS
	}
	min := base / 2
	if min < 1 {
		min = 1
	}
	return time.Duration(min+rand.Int63n(base-min+1)) * time.Millisecond
}

func (r *Runner) supervise(ctx context.Context, identity *Identity) error {
	attempt := 0
	for {
		if ctx.Err() != nil {
			r.logf("OpenTunnel Client 已停止")
			return nil
		}
		fatal, attached, err := r.session(ctx, identity)
		if ctx.Err() != nil {
			r.logf("OpenTunnel Client 已停止")
			return nil
		}
		if fatal != nil {
			r.logf("Bridge 發生無法重試的錯誤：%v", fatal)
			return fatal
		}
		if attached {
			attempt = 0
		}
		delay := bridgeBackoff(attempt)
		if attached {
			r.logf("Bridge 中斷：%v；%v 後重新連線", err, delay.Round(time.Millisecond))
		} else {
			r.logf("Bridge 連線失敗：%v；%v 後重試", err, delay.Round(time.Millisecond))
		}
		attempt++
		if err := sleepContext(ctx, delay); err != nil {
			r.logf("OpenTunnel Client 已停止")
			return nil
		}
	}
}

// session dials, attaches and serves one bridge connection. fatal is a
// non-retryable failure; attached reports whether the bridge reached the
// attached state before ending.
func (r *Runner) session(ctx context.Context, identity *Identity) (fatal error, attached bool, err error) {
	connectURL, err := r.api.ConnectURL(identity.ID)
	if err != nil {
		return err, false, nil
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: connectTimeoutMS * time.Millisecond,
		Subprotocols:     []string{subprotocol},
		Proxy:            http.ProxyFromEnvironment,
	}
	headers := http.Header{}
	headers.Set("User-Agent", "opentunnel/"+OpenTunnelVersion)
	ws, resp, dialErr := dialer.DialContext(ctx, connectURL, headers)
	if dialErr != nil {
		if resp != nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			_ = resp.Body.Close()
			return nil, false, fmt.Errorf("%v（HTTP %d: %s）", dialErr, resp.StatusCode, statusMessage(resp.StatusCode, body))
		}
		return nil, false, dialErr
	}
	closeOnCancel := make(chan struct{})
	defer close(closeOnCancel)
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.Close()
		case <-closeOnCancel:
		}
	}()

	// The watcher for session shutdown is replaced once the session context
	// exists; first attach has its own connect deadline.
	_ = ws.SetReadDeadline(time.Now().Add(connectTimeoutMS * time.Millisecond))
	attach := attachMessage{
		Type:      "attach",
		Token:     identity.Token,
		Transport: "ws",
		Routes:    []string{r.cfg.Route},
		Client:    clientInfo{Version: OpenTunnelVersion, MaxConns: maxConns},
	}
	attachBytes, _ := json.Marshal(attach)
	if err := ws.WriteMessage(websocket.TextMessage, attachBytes); err != nil {
		_ = ws.Close()
		return nil, false, err
	}

	heartbeat := time.Duration(heartbeatFallbackMS) * time.Millisecond
	idleTimeout := time.Duration(idleTimeoutFallbackMS) * time.Millisecond
	attachedOK := false
	for !attachedOK {
		mt, data, readErr := ws.ReadMessage()
		if readErr != nil {
			_ = ws.Close()
			if ctx.Err() != nil {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("等待 attach 回應失敗: %w", readErr)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, decodeErr := decodeServerMessage(string(data))
		if decodeErr != nil || msg == nil {
			continue
		}
		switch msg.Type {
		case "attached":
			attachedOK = true
			if msg.HeartbeatMS > 0 {
				heartbeat = time.Duration(msg.HeartbeatMS) * time.Millisecond
			}
			if heartbeat < time.Second {
				heartbeat = time.Second
			}
			if msg.IdleTimeoutMS > 0 {
				idleTimeout = time.Duration(msg.IdleTimeoutMS) * time.Millisecond
			}
			if idleTimeout < 5*time.Second {
				idleTimeout = 5 * time.Second
			}
			r.logf("Bridge 已連線（session=%s，heartbeat=%v，idle=%v）", msg.Session, heartbeat, idleTimeout)
		case "attach_error":
			_ = ws.Close()
			if isFatalAttachError(msg.Code) {
				return fmt.Errorf("bridge attach 被拒：%s", msg.Code), false, nil
			}
			return nil, false, fmt.Errorf("bridge attach 失敗：%s", msg.Code)
		case "ping":
			pong, _ := json.Marshal(timeMessage{Type: "pong", TimeSent: msg.TimeSent})
			_ = ws.WriteMessage(websocket.TextMessage, pong)
		}
	}

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &bridgeSession{
		runner:    r,
		ws:        ws,
		ctx:       sctx,
		cancel:    cancel,
		hostname:  identity.Hostname,
		controlCh: make(chan outboundMessage, 64),
		dataCh:    make(chan outboundMessage, outboundQueueSize),
		channels:  make(map[uint32]*bridgeChannel),
	}
	// Cancel (shutdown, writer failure, or parent cancellation) closes the
	// socket, unblocking ReadMessage.
	go func() {
		<-sctx.Done()
		_ = ws.Close()
	}()

	writerErr := make(chan error, 1)
	go s.writer(writerErr)
	go s.heartbeat(heartbeat)

	_ = ws.SetReadDeadline(time.Now().Add(idleTimeout))
	var endErr error
	attached = true
	for {
		mt, data, readErr := ws.ReadMessage()
		if readErr != nil {
			if s.ctx.Err() != nil {
				if ctx.Err() == nil {
					select {
					case werr := <-writerErr:
						if werr != nil && !errors.Is(werr, net.ErrClosed) {
							endErr = fmt.Errorf("bridge 寫入失敗: %w", werr)
						}
					default:
					}
				}
			} else {
				endErr = readErr
			}
			break
		}
		_ = ws.SetReadDeadline(time.Now().Add(idleTimeout))
		switch mt {
		case websocket.BinaryMessage:
			connID, payload, ok := decodeDataFrame(data)
			if !ok {
				continue
			}
			s.mu.Lock()
			ch := s.channels[connID]
			s.mu.Unlock()
			if ch == nil {
				continue
			}
			body := append([]byte(nil), payload...)
			if !s.deliver(ch, inboundItem{data: body}) {
				s.reset(connID, codeUpstreamIOError)
			}
		case websocket.TextMessage:
			msg, decodeErr := decodeServerMessage(string(data))
			if decodeErr != nil || msg == nil {
				continue
			}
			switch msg.Type {
			case "open":
				s.open(msg)
			case "end":
				s.mu.Lock()
				ch := s.channels[msg.Conn]
				s.mu.Unlock()
				if ch != nil && !s.deliver(ch, inboundItem{end: true}) {
					s.reset(msg.Conn, codeUpstreamIOError)
				}
			case "reset":
				s.drop(msg.Conn)
			case "ping":
				s.sendControl(timeMessage{Type: "pong", TimeSent: msg.TimeSent})
			case "drain":
				endErr = fmt.Errorf("server draining: %s", msg.Reason)
			case "pong", "attached", "attach_error":
				// Nothing to do.
			}
		}
		if endErr != nil {
			break
		}
	}

	cancel()
	_ = ws.Close()
	s.dropAll()
	s.wg.Wait()
	if ctx.Err() != nil {
		return nil, false, nil
	}
	if endErr == nil {
		endErr = errors.New("bridge closed")
	}
	return nil, attached, endErr
}

type outboundMessage struct {
	binary bool
	data   []byte
}

type bridgeSession struct {
	runner    *Runner
	ws        *websocket.Conn
	ctx       context.Context
	cancel    context.CancelFunc
	hostname  string
	controlCh chan outboundMessage
	dataCh    chan outboundMessage
	mu        sync.Mutex
	channels  map[uint32]*bridgeChannel
	wg        sync.WaitGroup
}

type bridgeChannel struct {
	conn    uint32
	route   string
	inbound chan inboundItem
	ctx     context.Context
	cancel  context.CancelFunc
}

type inboundItem struct {
	data []byte
	end  bool
}

func (s *bridgeSession) writer(errCh chan<- error) {
	sendErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
		s.cancel()
		_ = s.ws.Close()
	}
	for {
		msg, ok := s.nextOutbound()
		if !ok {
			return
		}
		messageType := websocket.TextMessage
		if msg.binary {
			messageType = websocket.BinaryMessage
		}
		if err := s.ws.WriteMessage(messageType, msg.data); err != nil {
			sendErr(err)
			return
		}
	}
}

func (s *bridgeSession) nextOutbound() (outboundMessage, bool) {
	// Control messages always win over queued data.
	select {
	case msg := <-s.controlCh:
		return msg, true
	default:
	}
	select {
	case msg := <-s.controlCh:
		return msg, true
	case msg := <-s.dataCh:
		return msg, true
	case <-s.ctx.Done():
		return outboundMessage{}, false
	}
}

func (s *bridgeSession) heartbeat(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if !s.sendControl(pingMessage{Type: "ping", TimeSent: uint64(time.Now().UnixMilli())}) {
				return
			}
		}
	}
}

func (s *bridgeSession) sendControl(v any) bool {
	data, err := json.Marshal(v)
	if err != nil {
		return false
	}
	select {
	case s.controlCh <- outboundMessage{data: data}:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *bridgeSession) sendData(frame []byte) bool {
	select {
	case s.dataCh <- outboundMessage{binary: true, data: frame}:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *bridgeSession) deliver(ch *bridgeChannel, item inboundItem) bool {
	timer := time.NewTimer(stalledChannelTimeout * time.Millisecond)
	defer timer.Stop()
	select {
	case ch.inbound <- item:
		return true
	case <-timer.C:
		return false
	case <-ch.ctx.Done():
		return true
	case <-s.ctx.Done():
		return true
	}
}

// drop removes a channel and cancels its handler. It reports whether the
// channel was still registered.
func (s *bridgeSession) drop(conn uint32) bool {
	s.mu.Lock()
	ch, ok := s.channels[conn]
	if ok {
		delete(s.channels, conn)
	}
	s.mu.Unlock()
	if ok {
		ch.cancel()
	}
	return ok
}

func (s *bridgeSession) reset(conn uint32, code string) {
	if s.drop(conn) {
		s.sendControl(resetMessage{Type: "reset", Conn: conn, Code: code})
	}
}

func (s *bridgeSession) dropAll() {
	s.mu.Lock()
	all := make([]*bridgeChannel, 0, len(s.channels))
	for id, ch := range s.channels {
		all = append(all, ch)
		delete(s.channels, id)
	}
	s.mu.Unlock()
	for _, ch := range all {
		ch.cancel()
	}
}

func (s *bridgeSession) open(msg *serverMessage) {
	route, ok := routeForSNI(msg.SNI, s.hostname)
	if !ok || route != s.runner.cfg.Route {
		s.reset(msg.Conn, codeUnknownRoute)
		return
	}
	if s.runner.cfg.Target == "" {
		s.reset(msg.Conn, codeUnknownRoute)
		return
	}
	s.mu.Lock()
	if len(s.channels) >= maxConns {
		s.mu.Unlock()
		s.reset(msg.Conn, codeTooManyConnections)
		return
	}
	chCtx, chCancel := context.WithCancel(s.ctx)
	ch := &bridgeChannel{
		conn:    msg.Conn,
		route:   route,
		inbound: make(chan inboundItem, inboundQueueSize),
		ctx:     chCtx,
		cancel:  chCancel,
	}
	s.channels[msg.Conn] = ch
	s.mu.Unlock()

	s.wg.Add(1)
	go s.runner.handleChannel(s, ch, s.runner.cfg.Target, msg.Peer, msg.SNI)
}

type bridgeAddr string

func (a bridgeAddr) Network() string { return "tcp" }
func (a bridgeAddr) String() string  { return string(a) }

// bridgeConn adapts one bridge channel to net.Conn so crypto/tls can
// terminate TLS locally. Read consumes inbound TLS records; Write emits
// binary bridge frames.
type bridgeConn struct {
	ctx      context.Context
	connID   uint32
	inbound  <-chan inboundItem
	session  *bridgeSession
	peer     string
	leftover []byte
	endOnce  sync.Once
}

func (c *bridgeConn) Read(p []byte) (int, error) {
	if len(c.leftover) > 0 {
		n := copy(p, c.leftover)
		c.leftover = c.leftover[n:]
		return n, nil
	}
	for {
		select {
		case item, ok := <-c.inbound:
			if !ok || item.end {
				return 0, io.EOF
			}
			if len(item.data) == 0 {
				continue
			}
			n := copy(p, item.data)
			if n < len(item.data) {
				c.leftover = append(c.leftover[:0], item.data[n:]...)
			}
			return n, nil
		case <-c.ctx.Done():
			return 0, net.ErrClosed
		}
	}
}

func (c *bridgeConn) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > 30*1024 {
			n = 30 * 1024
		}
		if !c.session.sendData(encodeDataFrame(c.connID, p[:n])) {
			return written, net.ErrClosed
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

func (c *bridgeConn) sendEnd() {
	c.endOnce.Do(func() {
		c.session.sendControl(endMessage{Type: "end", Conn: c.connID})
	})
}

func (c *bridgeConn) Close() error {
	if c.ctx.Err() == nil {
		c.sendEnd()
	}
	return nil
}

func (c *bridgeConn) LocalAddr() net.Addr              { return bridgeAddr("opentunnel") }
func (c *bridgeConn) RemoteAddr() net.Addr             { return bridgeAddr(c.peer) }
func (c *bridgeConn) SetDeadline(time.Time) error      { return nil }
func (c *bridgeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *bridgeConn) SetWriteDeadline(time.Time) error { return nil }

// handleChannel terminates TLS for a single visitor connection and forwards
// the decrypted stream to the configured local target.
func (r *Runner) handleChannel(s *bridgeSession, ch *bridgeChannel, target, peer, sni string) {
	defer s.wg.Done()
	defer s.drop(ch.conn)
	defer ch.cancel()

	tlsCfg := r.tlsPtr.Load()
	if tlsCfg == nil {
		s.reset(ch.conn, codeUpstreamIOError)
		return
	}
	vc := &bridgeConn{
		ctx:     ch.ctx,
		connID:  ch.conn,
		inbound: ch.inbound,
		session: s,
		peer:    peer,
	}
	tlsConn := tls.Server(vc, tlsCfg)
	if err := tlsConn.HandshakeContext(ch.ctx); err != nil {
		if ch.ctx.Err() == nil {
			r.logf("TLS 握手失敗（conn=%d sni=%s）：%v", ch.conn, sni, err)
			s.reset(ch.conn, codeUpstreamIOError)
		}
		return
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	upstream, err := dialer.DialContext(ch.ctx, "tcp", target)
	if err != nil {
		if ch.ctx.Err() == nil {
			r.logf("連線本機目標 %s 失敗（conn=%d）：%v", target, ch.conn, err)
			s.reset(ch.conn, codeUpstreamConnectFailed)
		}
		_ = tlsConn.Close()
		return
	}
	if tcp, ok := upstream.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	// Tell the loopback gateway the visitor's real address (for per-IP rate
	// limiting). Non-loopback targets get no prefix.
	if hdr := proxyV1Header(peer, target); hdr != "" {
		_ = upstream.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, werr := io.WriteString(upstream, hdr)
		_ = upstream.SetWriteDeadline(time.Time{})
		if werr != nil {
			if ch.ctx.Err() == nil {
				r.logf("傳送本機閘道連線資訊失敗（conn=%d）：%v", ch.conn, werr)
				s.reset(ch.conn, codeUpstreamConnectFailed)
			}
			_ = upstream.Close()
			_ = tlsConn.Close()
			return
		}
	}

	// Canceling the channel (server reset or bridge shutdown) must unblock
	// both copy directions even if the upstream is idle.
	go func() {
		<-ch.ctx.Done()
		_ = tlsConn.Close()
		_ = upstream.Close()
	}()

	errCh := make(chan error, 2)
	go func() {
		_, copyErr := io.Copy(upstream, tlsConn)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		vc.sendEnd()
		errCh <- copyErr
	}()
	go func() {
		_, copyErr := io.Copy(tlsConn, upstream)
		_ = tlsConn.CloseWrite()
		errCh <- copyErr
	}()

	var firstErr error
	activeAtError := false
	for i := 0; i < 2; i++ {
		copyErr := <-errCh
		if copyErr != nil && firstErr == nil {
			firstErr = copyErr
			activeAtError = ch.ctx.Err() == nil
			_ = tlsConn.Close()
			_ = upstream.Close()
		}
	}
	_ = tlsConn.Close()
	_ = upstream.Close()
	ch.cancel()
	if firstErr != nil && activeAtError && !errors.Is(firstErr, net.ErrClosed) {
		r.logf("本機轉發錯誤（conn=%d route=%s）：%v", ch.conn, ch.route, firstErr)
		s.reset(ch.conn, codeUpstreamIOError)
	}
}
