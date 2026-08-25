// warp-pool-gateway 是 WARP 代理池的统一入口。
//
// 单端口同时讲 HTTP 代理（CONNECT + 绝对 URI）和 SOCKS5 两种协议，可选
// 用户名密码认证；出口方向按轮询（round-robin）把每条连接分发到一组
// SOCKS5 上游（每个上游对应一条独立的 wireproxy/WARP 隧道），拨号失败
// 自动切换下一个节点，并在后台周期性探测各节点的真实出口 IP 与延迟。
//
// 环境变量：
//
//	LISTEN           对外监听地址（默认 ":2080"）
//	STATUS_LISTEN    状态页监听地址（默认 ":8081"，设为 "-" 关闭）
//	UPSTREAMS        上游列表，逗号分隔（必填），如 socks5://warp-1:1080,socks5://warp-2:1080
//	PROXY_USER       代理认证用户名（与 PROXY_PASS 同时设置才启用认证）
//	PROXY_PASS       代理认证密码
//	HEALTH_URL       健康探测地址（默认 Cloudflare trace，可解析出出口 IP）
//	HEALTH_INTERVAL  探测间隔（默认 60s）
//	DIAL_TIMEOUT     上游拨号超时（默认 15s）
package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	version   = "1.0.0"
	startTime = time.Now()

	ipRe   = regexp.MustCompile(`(?m)^ip=\s*(.*)$`)
	warpRe = regexp.MustCompile(`(?m)^warp=\s*(.*)$`)
)

// ---------------------------- 配置 ----------------------------

type Config struct {
	Listen         string
	StatusListen   string
	Upstreams      string
	ProxyUser      string
	ProxyPass      string
	HealthURL      string
	HealthInterval time.Duration
	DialTimeout    time.Duration
}

func envStr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envDur(key, def string) time.Duration {
	d, err := time.ParseDuration(envStr(key, def))
	if err != nil {
		log.Fatalf("invalid duration for %s: %v", key, err)
	}
	return d
}

func loadConfig() *Config {
	c := &Config{
		Listen:         envStr("LISTEN", ":2080"),
		StatusListen:   envStr("STATUS_LISTEN", ":8081"),
		Upstreams:      envStr("UPSTREAMS", ""),
		ProxyUser:      envStr("PROXY_USER", ""),
		ProxyPass:      envStr("PROXY_PASS", ""),
		HealthURL:      envStr("HEALTH_URL", "https://www.cloudflare.com/cdn-cgi/trace"),
		HealthInterval: envDur("HEALTH_INTERVAL", "60s"),
		DialTimeout:    envDur("DIAL_TIMEOUT", "15s"),
	}
	if c.Upstreams == "" {
		log.Fatal("UPSTREAMS is required, e.g. UPSTREAMS=socks5://warp-1:1080,socks5://warp-2:1080")
	}
	return c
}

func (c *Config) AuthEnabled() bool {
	return c.ProxyUser != "" && c.ProxyPass != ""
}

// ---------------------------- 上游节点 ----------------------------

type Node struct {
	Name string
	Addr string
	User string // 上游 socks5 认证（wireproxy 默认无认证，留空即可）
	Pass string

	healthy     atomic.Bool
	fails       atomic.Int64
	egressIP    atomic.Value // string
	warpOn      atomic.Bool
	latencyMs   atomic.Int64
	lastCheckAt atomic.Value // time.Time
	lastError   atomic.Value // string
	totalConns  atomic.Int64
	activeConns atomic.Int64
}

func NewNode(name, addr, user, pass string) *Node {
	n := &Node{Name: name, Addr: addr, User: user, Pass: pass}
	n.healthy.Store(true)
	n.egressIP.Store("")
	n.lastCheckAt.Store(time.Time{})
	n.lastError.Store("")
	return n
}

func (n *Node) RecordOK() {
	n.fails.Store(0)
	n.healthy.Store(true)
}

func (n *Node) RecordErr(err error) {
	n.lastError.Store(err.Error())
	if n.fails.Add(1) >= 3 {
		n.healthy.Store(false)
	}
}

func (n *Node) Snapshot() NodeStatus {
	return NodeStatus{
		Name:        n.Name,
		Addr:        n.Addr,
		Healthy:     n.healthy.Load(),
		EgressIP:    n.egressIP.Load().(string),
		Warp:        n.warpOn.Load(),
		LatencyMs:   n.latencyMs.Load(),
		TotalConns:  n.totalConns.Load(),
		ActiveConns: n.activeConns.Load(),
		LastCheck:   n.lastCheckAt.Load().(time.Time).Format(time.RFC3339),
		LastError:   n.lastError.Load().(string),
	}
}

type NodeStatus struct {
	Name        string `json:"name"`
	Addr        string `json:"addr"`
	Healthy     bool   `json:"healthy"`
	EgressIP    string `json:"egress_ip"`
	Warp        bool   `json:"warp"`
	LatencyMs   int64  `json:"latency_ms"`
	TotalConns  int64  `json:"total_conns"`
	ActiveConns int64  `json:"active_conns"`
	LastCheck   string `json:"last_check"`
	LastError   string `json:"last_error"`
}

type Status struct {
	Version       string       `json:"version"`
	Listen        string       `json:"listen"`
	UptimeSec     int64        `json:"uptime_sec"`
	TotalRequests int64        `json:"total_requests"`
	ActiveTunnels int64        `json:"active_tunnels"`
	AuthEnabled   bool         `json:"auth_enabled"`
	Nodes         []NodeStatus `json:"nodes"`
}

// ---------------------------- 节点池 ----------------------------

type Pool struct {
	nodes []*Node
	rr    atomic.Uint64
}

func parseUpstreams(raw string) ([]*Node, error) {
	var nodes []*Node
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "://") {
			part = "socks5://" + part
		}
		u, err := url.Parse(part)
		if err != nil || u.Hostname() == "" {
			return nil, fmt.Errorf("invalid upstream %q", part)
		}
		port := u.Port()
		if port == "" {
			port = "1080"
		}
		n := NewNode(u.Hostname(), net.JoinHostPort(u.Hostname(), port), u.User.Username(), "")
		if pw, ok := u.User.Password(); ok {
			n.Pass = pw
		}
		nodes = append(nodes, n)
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no valid upstreams in UPSTREAMS")
	}
	return nodes, nil
}

// dial 从轮询位置开始尝试各上游：第一圈只走健康节点，全部失败则第二圈
// 无视健康标记强行尝试（比直接拒绝更好）。
func (p *Pool) dial(ctx context.Context, target string, timeout time.Duration) (net.Conn, *Node, error) {
	n := len(p.nodes)
	start := int(p.rr.Add(1)-1) % n
	lastErr := fmt.Errorf("no upstream attempted")
	for pass := 0; pass < 2; pass++ {
		for i := 0; i < n; i++ {
			nd := p.nodes[(start+i)%n]
			if pass == 0 && !nd.healthy.Load() {
				continue
			}
			conn, err := socks5Dial(ctx, nd, target, timeout)
			if err == nil {
				nd.RecordOK()
				nd.totalConns.Add(1)
				return conn, nd, nil
			}
			nd.RecordErr(err)
			lastErr = fmt.Errorf("%s: %w", nd.Name, err)
		}
	}
	return nil, nil, lastErr
}

// ---------------------------- SOCKS5 客户端 ----------------------------

// socks5Dial 通过上游 SOCKS5 服务器建立到 target(host:port) 的连接。
// 无第三方依赖的最小实现：no-auth / user-pass 协商 + CONNECT，域名走
// ATYP=0x03 由上游（WARP 侧）解析，避免本地 DNS 污染。
func socks5Dial(ctx context.Context, n *Node, target string, timeout time.Duration) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, fmt.Errorf("socks5: bad target %q: %w", target, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("socks5: bad port in %q", target)
	}

	var d net.Dialer
	d.Timeout = timeout
	conn, err := d.DialContext(ctx, "tcp", n.Addr)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(timeout))
	fail := func(e error) (net.Conn, error) { conn.Close(); return nil, e }

	// 方法协商
	var greet []byte
	if n.User != "" {
		greet = []byte{5, 2, 0, 2} // VER, NMETHODS, no-auth, user-pass
	} else {
		greet = []byte{5, 1, 0} // VER, NMETHODS, no-auth
	}
	if _, err := conn.Write(greet); err != nil {
		return fail(err)
	}
	mh := make([]byte, 2)
	if _, err := io.ReadFull(conn, mh); err != nil {
		return fail(err)
	}
	if mh[0] != 5 {
		return fail(fmt.Errorf("socks5: unexpected version %d", mh[0]))
	}
	switch mh[1] {
	case 0: // 无需认证
	case 2: // RFC 1929 用户名密码
		u, pw := []byte(n.User), []byte(n.Pass)
		if len(u) > 255 || len(pw) > 255 {
			return fail(fmt.Errorf("socks5: credentials too long"))
		}
		authReq := make([]byte, 0, 3+len(u)+1+len(pw))
		authReq = append(authReq, 1, byte(len(u)))
		authReq = append(authReq, u...)
		authReq = append(authReq, byte(len(pw)))
		authReq = append(authReq, pw...)
		if _, err := conn.Write(authReq); err != nil {
			return fail(err)
		}
		ar := make([]byte, 2)
		if _, err := io.ReadFull(conn, ar); err != nil {
			return fail(err)
		}
		if ar[1] != 0 {
			return fail(fmt.Errorf("socks5: upstream auth failed"))
		}
	default:
		return fail(fmt.Errorf("socks5: upstream refused offered auth methods"))
	}

	// CONNECT 请求
	var atyp byte
	var addrBytes []byte
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			atyp, addrBytes = 1, v4
		} else {
			atyp, addrBytes = 4, ip.To16()
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			return fail(fmt.Errorf("socks5: invalid host %q", host))
		}
		atyp = 3
		addrBytes = append([]byte{byte(len(host))}, host...)
	}
	req := []byte{5, 1, 0, atyp}
	req = append(req, addrBytes...)
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := conn.Write(req); err != nil {
		return fail(err)
	}

	rh := make([]byte, 4)
	if _, err := io.ReadFull(conn, rh); err != nil {
		return fail(err)
	}
	if rh[0] != 5 {
		return fail(fmt.Errorf("socks5: unexpected reply version"))
	}
	if rh[1] != 0 {
		return fail(fmt.Errorf("socks5: connect rejected (rep=%d)", rh[1]))
	}
	switch rh[3] {
	case 1:
		if _, err := io.CopyN(io.Discard, conn, 4+2); err != nil {
			return fail(err)
		}
	case 4:
		if _, err := io.CopyN(io.Discard, conn, 16+2); err != nil {
			return fail(err)
		}
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			return fail(err)
		}
		if _, err := io.CopyN(io.Discard, conn, int64(l[0])+2); err != nil {
			return fail(err)
		}
	default:
		return fail(fmt.Errorf("socks5: unknown bound address type"))
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// ---------------------------- 网关服务 ----------------------------

type Server struct {
	cfg       *Config
	pool      *Pool
	transport *http.Transport
	totalReq  atomic.Int64
	activeTun atomic.Int64
}

func (s *Server) Snapshot() Status {
	nodes := make([]NodeStatus, 0, len(s.pool.nodes))
	for _, n := range s.pool.nodes {
		nodes = append(nodes, n.Snapshot())
	}
	return Status{
		Version:       version,
		Listen:        s.cfg.Listen,
		UptimeSec:     int64(time.Since(startTime).Seconds()),
		TotalRequests: s.totalReq.Load(),
		ActiveTunnels: s.activeTun.Load(),
		AuthEnabled:   s.cfg.AuthEnabled(),
		Nodes:         nodes,
	}
}

// handleConn 是所有入站连接的入口：偷看首字节区分协议，
// 0x05 走 SOCKS5，其余按 HTTP 代理处理。
func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second)) // 协议握手超时
	br := bufio.NewReader(conn)
	head, err := br.Peek(1)
	if err != nil {
		return
	}
	if head[0] == 0x05 {
		s.serveSocks(conn, br)
	} else {
		s.serveHTTP(conn, br)
	}
}

// ---------------------------- HTTP 代理 ----------------------------

func (s *Server) serveHTTP(conn net.Conn, br *bufio.Reader) {
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if !s.httpAuthorized(req.Header) {
			s.replySimple(conn, http.StatusProxyAuthRequired, "proxy authentication required", true)
			return
		}
		conn.SetDeadline(time.Time{})

		if req.Method == http.MethodConnect {
			s.totalReq.Add(1)
			s.tunnel(conn, br, normalizeTarget(req.Host))
			return
		}
		if !req.URL.IsAbs() {
			// 直接以源形式访问代理端口，不是代理请求
			s.replySimple(conn, http.StatusBadRequest,
				"warp-pool gateway: configure your client to use this port as an HTTP proxy", false)
			return
		}
		s.totalReq.Add(1)
		if !s.forward(conn, req) {
			return
		}
		keepAlive := req.ProtoAtLeast(1, 1) && !req.Close &&
			!strings.EqualFold(req.Header.Get("Connection"), "close")
		if !keepAlive {
			return
		}
	}
}

func (s *Server) httpAuthorized(h http.Header) bool {
	if !s.cfg.AuthEnabled() {
		return true
	}
	auth := h.Get("Proxy-Authorization")
	if !strings.HasPrefix(auth, "Basic ") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(auth, "Basic ")))
	if err != nil {
		return false
	}
	cred := string(raw)
	idx := strings.IndexByte(cred, ':')
	if idx < 0 {
		return false
	}
	user, pass := cred[:idx], cred[idx+1:]
	return subtle.ConstantTimeCompare([]byte(user), []byte(s.cfg.ProxyUser)) == 1 &&
		subtle.ConstantTimeCompare([]byte(pass), []byte(s.cfg.ProxyPass)) == 1
}

// forward 转发普通（非 CONNECT）HTTP 代理请求：经 WARP 池 RoundTrip。
func (s *Server) forward(conn net.Conn, req *http.Request) bool {
	removeHopHeaders(req.Header)
	req.RequestURI = ""
	resp, err := s.transport.RoundTrip(req)
	if err != nil {
		s.replySimple(conn, http.StatusBadGateway, "warp pool upstream failed: "+err.Error(), false)
		return false
	}
	defer resp.Body.Close()
	if err := resp.Write(conn); err != nil {
		return false
	}
	// 排干残余请求体，保证 keep-alive 连接上能继续读下一个请求
	io.Copy(io.Discard, req.Body)
	return true
}

// tunnel 处理 CONNECT：经 WARP 池拨号后双向透传（HTTPS/SSE 等长连接均适用）。
func (s *Server) tunnel(conn net.Conn, br *bufio.Reader, target string) {
	up, node, err := s.pool.dial(context.Background(), target, s.cfg.DialTimeout)
	if err != nil {
		log.Printf("[proxy] CONNECT %s: no healthy upstream (%v)", target, err)
		s.replySimple(conn, http.StatusBadGateway, "all WARP upstreams failed: "+err.Error(), false)
		return
	}
	defer up.Close()
	node.activeConns.Add(1)
	defer node.activeConns.Add(-1)
	s.activeTun.Add(1)
	defer s.activeTun.Add(-1)
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	log.Printf("[proxy] CONNECT %s via %s (egress %s)", target, node.Name, node.egressIP.Load())
	relay(conn, br, up)
}

// relay 双向搬运字节；任一方向结束即关闭两端，另一方向随之解除阻塞。
func relay(client net.Conn, clientReader io.Reader, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(upstream, clientReader)
		done <- struct{}{}
	}()
	go func() {
		io.Copy(client, upstream)
		done <- struct{}{}
	}()
	<-done
	client.Close()
	upstream.Close()
	<-done
}

func (s *Server) replySimple(conn net.Conn, code int, body string, proxyAuth bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", code, http.StatusText(code))
	if proxyAuth {
		b.WriteString("Proxy-Authenticate: Basic realm=\"warp-pool\"\r\n")
	}
	fmt.Fprintf(&b, "Content-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(body)+1)
	b.WriteString(body)
	b.WriteString("\n")
	conn.Write([]byte(b.String()))
}

func removeHopHeaders(h http.Header) {
	if c := h.Get("Connection"); c != "" {
		for _, tok := range strings.Split(c, ",") {
			h.Del(strings.TrimSpace(tok))
		}
	}
	for _, k := range []string{
		"Connection", "Proxy-Connection", "Keep-Alive",
		"Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer",
		"Transfer-Encoding", "Upgrade",
	} {
		h.Del(k)
	}
}

func normalizeTarget(t string) string {
	t = strings.TrimSpace(t)
	if t == "" {
		return t
	}
	if _, _, err := net.SplitHostPort(t); err != nil {
		return net.JoinHostPort(t, "443")
	}
	return t
}

// ---------------------------- SOCKS5 服务端 ----------------------------

func (s *Server) serveSocks(conn net.Conn, br *bufio.Reader) {
	// 首字节 0x05 已被 Peek 过，未消费，这里正常读取整个协商头
	gh := make([]byte, 2)
	if _, err := io.ReadFull(br, gh); err != nil {
		return
	}
	if gh[0] != 5 {
		return
	}
	methods := make([]byte, int(gh[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	supports := func(m byte) bool {
		for _, x := range methods {
			if x == m {
				return true
			}
		}
		return false
	}

	if s.cfg.AuthEnabled() {
		if !supports(0x02) {
			conn.Write([]byte{5, 0xff})
			return
		}
		if _, err := conn.Write([]byte{5, 0x02}); err != nil {
			return
		}
		ah := make([]byte, 2)
		if _, err := io.ReadFull(br, ah); err != nil {
			return
		}
		if ah[0] != 1 {
			return
		}
		user := make([]byte, ah[1])
		if _, err := io.ReadFull(br, user); err != nil {
			return
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(br, pl); err != nil {
			return
		}
		pass := make([]byte, pl[0])
		if _, err := io.ReadFull(br, pass); err != nil {
			return
		}
		if subtle.ConstantTimeCompare(user, []byte(s.cfg.ProxyUser)) != 1 ||
			subtle.ConstantTimeCompare(pass, []byte(s.cfg.ProxyPass)) != 1 {
			conn.Write([]byte{1, 1})
			return
		}
		if _, err := conn.Write([]byte{1, 0}); err != nil {
			return
		}
	} else {
		if !supports(0x00) {
			conn.Write([]byte{5, 0xff})
			return
		}
		if _, err := conn.Write([]byte{5, 0x00}); err != nil {
			return
		}
	}

	// 请求：VER CMD RSV ATYP DST.ADDR DST.PORT
	rh := make([]byte, 4)
	if _, err := io.ReadFull(br, rh); err != nil {
		return
	}
	if rh[0] != 5 {
		return
	}
	var host string
	switch rh[3] {
	case 1:
		b := make([]byte, 4)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 4:
		b := make([]byte, 16)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(br, l); err != nil {
			return
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = string(b)
	default:
		s.socksReply(conn, 8) // 地址类型不支持
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(br, pb); err != nil {
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb))))

	if rh[1] != 1 { // 只支持 CONNECT
		s.socksReply(conn, 7)
		return
	}
	s.totalReq.Add(1)
	up, node, err := s.pool.dial(context.Background(), target, s.cfg.DialTimeout)
	if err != nil {
		log.Printf("[proxy] SOCKS5 %s: no healthy upstream (%v)", target, err)
		s.socksReply(conn, 1)
		return
	}
	defer up.Close()
	node.activeConns.Add(1)
	defer node.activeConns.Add(-1)
	s.activeTun.Add(1)
	defer s.activeTun.Add(-1)
	if err := s.socksReply(conn, 0); err != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	log.Printf("[proxy] SOCKS5 %s via %s (egress %s)", target, node.Name, node.egressIP.Load())
	relay(conn, br, up)
}

func (s *Server) socksReply(conn net.Conn, rep byte) error {
	// VER REP RSV ATYP=IPv4 BND.ADDR BND.PORT
	_, err := conn.Write([]byte{5, rep, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}

// ---------------------------- 健康检查 ----------------------------

func (s *Server) healthLoop() {
	s.probeAll()
	t := time.NewTicker(s.cfg.HealthInterval)
	defer t.Stop()
	for range t.C {
		s.probeAll()
	}
}

func (s *Server) probeAll() {
	var wg sync.WaitGroup
	for _, n := range s.pool.nodes {
		wg.Add(1)
		go func(n *Node) {
			defer wg.Done()
			s.probeNode(n)
		}(n)
	}
	wg.Wait()
}

// probeNode 通过该节点访问 HEALTH_URL（默认 Cloudflare trace），
// 解析真实出口 IP 与 warp 标记，失败则将节点标记为不健康。
func (s *Server) probeNode(n *Node) {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return socks5Dial(ctx, n, addr, s.cfg.DialTimeout)
		},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: s.cfg.DialTimeout,
	}
	client := &http.Client{Transport: tr, Timeout: s.cfg.DialTimeout + 10*time.Second}

	start := time.Now()
	var body string
	var code int
	err := func() error {
		resp, err := client.Get(s.cfg.HealthURL)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		code = resp.StatusCode
		b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		if err != nil {
			return err
		}
		body = string(b)
		return nil
	}()

	wasHealthy := n.healthy.Load()
	n.lastCheckAt.Store(time.Now())
	if err != nil || code != http.StatusOK {
		n.lastError.Store(fmt.Sprintf("probe failed: status=%d err=%v", code, err))
		n.healthy.Store(false)
		if wasHealthy {
			log.Printf("[health] node %s DOWN: %v", n.Name, err)
		}
		return
	}
	n.RecordOK()
	n.lastError.Store("")
	n.latencyMs.Store(time.Since(start).Milliseconds())
	if m := ipRe.FindStringSubmatch(body); m != nil {
		n.egressIP.Store(strings.TrimSpace(m[1]))
	}
	if m := warpRe.FindStringSubmatch(body); m != nil {
		n.warpOn.Store(strings.TrimSpace(m[1]) == "on")
	}
	if !wasHealthy {
		log.Printf("[health] node %s RECOVERED: egress=%s warp=%v latency=%dms",
			n.Name, n.egressIP.Load(), n.warpOn.Load(), n.latencyMs.Load())
	}
}

// ---------------------------- 状态页 ----------------------------

func (s *Server) serveStatus() {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(s.Snapshot())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, s.renderHTML())
	})
	log.Printf("status page listening on %s (/ and /status)", s.cfg.StatusListen)
	log.Fatal(http.ListenAndServe(s.cfg.StatusListen, mux))
}

func (s *Server) renderHTML() string {
	st := s.Snapshot()
	var b strings.Builder
	b.WriteString(`<!doctype html><html><head><meta charset="utf-8">`)
	b.WriteString(`<meta http-equiv="refresh" content="5"><title>WARP Proxy Pool</title>`)
	b.WriteString(`<style>body{font-family:system-ui,-apple-system,sans-serif;margin:2rem;background:#0f172a;color:#e2e8f0}`)
	b.WriteString(`h1{font-size:1.2rem}small{color:#94a3b8}table{border-collapse:collapse;width:100%;margin-top:1rem}`)
	b.WriteString(`th,td{padding:.5rem .75rem;border-bottom:1px solid #334155;text-align:left;font-size:.9rem}`)
	b.WriteString(`.ok{color:#4ade80}.bad{color:#f87171}</style></head><body>`)
	b.WriteString("<h1>WARP Proxy Pool</h1>")
	fmt.Fprintf(&b, "<small>version %s &middot; uptime %ds &middot; requests %d &middot; active tunnels %d &middot; auth %v</small>",
		st.Version, st.UptimeSec, st.TotalRequests, st.ActiveTunnels, st.AuthEnabled)
	b.WriteString("<table><tr><th>node</th><th>status</th><th>egress ip</th><th>warp</th><th>latency</th><th>conns (active/total)</th><th>last check</th><th>error</th></tr>")
	for _, n := range st.Nodes {
		status := `<span class="ok">&#9679; healthy</span>`
		if !n.Healthy {
			status = `<span class="bad">&#9679; down</span>`
		}
		errMsg := html.EscapeString(n.LastError)
		if r := []rune(errMsg); len(r) > 60 {
			errMsg = string(r[:60]) + "..."
		}
		fmt.Fprintf(&b,
			"<tr><td>%s<br><small>%s</small></td><td>%s</td><td>%s</td><td>%v</td><td>%d ms</td><td>%d / %d</td><td><small>%s</small></td><td><small>%s</small></td></tr>",
			html.EscapeString(n.Name), html.EscapeString(n.Addr), status,
			html.EscapeString(n.EgressIP), n.Warp, n.LatencyMs,
			n.ActiveConns, n.TotalConns, n.LastCheck, errMsg)
	}
	b.WriteString("</table></body></html>")
	return b.String()
}

// ---------------------------- main ----------------------------

func main() {
	log.SetFlags(log.LstdFlags)
	cfg := loadConfig()

	nodes, err := parseUpstreams(cfg.Upstreams)
	if err != nil {
		log.Fatal(err)
	}
	pool := &Pool{nodes: nodes}

	srv := &Server{cfg: cfg, pool: pool}
	srv.transport = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, _, err := pool.dial(ctx, addr, cfg.DialTimeout)
			return c, err
		},
		DisableKeepAlives:   true, // 每个请求独立连接，保证出口轮询生效
		TLSHandshakeTimeout: cfg.DialTimeout,
	}

	go srv.healthLoop()
	if cfg.StatusListen != "" && cfg.StatusListen != "-" {
		go srv.serveStatus()
	}
	if !cfg.AuthEnabled() {
		log.Printf("WARNING: PROXY_USER/PROXY_PASS not set - the proxy is OPEN to everyone!")
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Fatalf("listen %s: %v", cfg.Listen, err)
	}
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.Name
	}
	log.Printf("warp-pool-gateway %s listening on %s (http + socks5), upstreams: [%s], health: %s every %s",
		version, cfg.Listen, strings.Join(names, ", "), cfg.HealthURL, cfg.HealthInterval)

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			log.Fatalf("accept: %v", err)
		}
		go srv.handleConn(conn)
	}
}
