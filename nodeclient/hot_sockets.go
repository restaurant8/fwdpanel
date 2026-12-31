package main

import (
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var errHandoff = errors.New("监听交接失败")

// 私有、长度受限的帧。不能用会预读的解码器越过边界，否则会丢失 SCM_RIGHTS。
func writeLocal(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil || len(b) > recoveryMaxSize {
		return errHandoff
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(b)))
	if n, err := w.Write(header[:]); err != nil {
		return err
	} else if n != len(header) {
		return io.ErrShortWrite
	}
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}
func readLocal(r io.Reader, v any) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(header[:])
	if n > recoveryMaxSize {
		return errHandoff
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

type socketKey struct {
	Rule uint
	Host string
	Port int
	Kind string
}
type localState struct {
	DrainV2               bool
	ID, UID, Config, Base string
	Auth                  [32]byte
	Cert, Key             []byte
	Sockets               []socketKey
	Active                int64
	Ports                 syncReq
}
type fileSocket interface{ File() (*os.File, error) }

func hasReverseHop(out *outCfg) bool {
	for ; out != nil; out = out.Fallback {
		if out.Reverse {
			return true
		}
	}
	return false
}

// 交接期间不允许两代使用独立的限额桶，也不拆开反向连接或 DTLS 的会话状态。
func (c *control) hotEligible() bool { return c.hotBlock() == "" }

func (c *control) hotBlock() string {
	s := c.service
	switch {
	case s == nil || !s.upgradeEnabled || blockSystemCommands():
		return "本机未授权或当前连接不支持远程升级"
	case s.worker == nil || s.worker.link == nil:
		return "未启用热升级看护，需等待空闲"
	case s.previous.Load() != nil:
		return "正在验证或排空上一代连接"
	case udpConns.Load() != 0 || c.in.udpLive.Load() != 0:
		return "正在使用 UDP 会话，需等待空闲"
	}
	c.tmu.Lock()
	busy := len(c.terms) > 0
	c.tmu.Unlock()
	if busy {
		return "请先结束在线终端"
	}
	c.in.mu.Lock()
	defer c.in.mu.Unlock()
	if c.in.revPort != 0 {
		return "反向隧道无法交接，需等待空闲"
	}
	for _, l := range c.in.ls {
		r := l.cfg.Load()
		switch {
		case l.err != "" || r == nil:
			return "入口监听异常，需先恢复"
		case len(l.lns) == 0:
			return "存在纯 UDP 规则，需等待空闲"
		case r.UserSpeed > 0 || r.RuleSpeed > 0 || r.ConnLimit > 0 || r.UserConns > 0 || r.IPLimit > 0 || r.RuleIPs > 0:
			return "限速或连接配额无法跨进程共享，需等待空闲"
		case hasReverseHop(r.Out):
			return "反向隧道无法交接，需等待空闲"
		}
	}
	e := s.out
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.faults != 0:
		return "出口监听异常，需先恢复"
	case e.udp != nil || e.wanted != nil && e.wanted.EnableUDP:
		return "原生 UDP 出口无法交接，需等待空闲"
	case e.wanted != nil && len(e.wanted.Reverse) != 0:
		return "反向隧道无法交接，需等待空闲"
	case len(c.in.ls)+len(e.listeners) == 0:
		return "没有可交接的 TCP 监听，空闲时可升级"
	}
	if e.wanted != nil {
		for _, r := range e.wanted.Rules {
			if hasReverseHop(r.Next) {
				return "链路包含反向隧道，需等待空闲"
			}
		}
	}
	return ""
}

func (c *control) exportListeners(ch *net.UnixConn, t *upgradeTrial) error {
	cert := startupIdentity
	if cert == nil || cert.Leaf == nil {
		return errHandoff
	}
	key, ok := cert.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return errHandoff
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	state := localState{DrainV2: true, Auth: c.service.auth, ID: t.ID, UID: c.uid, Config: t.Config, Base: c.panelURL(), Cert: cert.Leaf.Raw, Key: der, Active: tcpConns.Load()}
	var sockets []fileSocket
	add := func(k socketKey, v any) bool {
		f, ok := v.(fileSocket)
		if !ok {
			return false
		}
		state.Sockets = append(state.Sockets, k)
		sockets = append(sockets, f)
		return true
	}
	in, e := c.in, c.service.out
	e.reportPorts(&state.Ports)
	state.Ports.Rules = in.statuses()
	in.mu.Lock()
	for _, l := range in.ls {
		for host, v := range l.lns {
			if !add(socketKey{l.id, host, l.port, "tcp"}, v) {
				in.mu.Unlock()
				return errHandoff
			}
		}
		for host, v := range l.pcs {
			if !add(socketKey{l.id, host, l.port, "udp"}, v) {
				in.mu.Unlock()
				return errHandoff
			}
		}
	}
	in.mu.Unlock()
	e.mu.Lock()
	for kind, v := range e.listeners {
		wrap, ok := v.Listener.(*exportableListener)
		if !ok || !add(socketKey{0, tunnelBindHost(), v.Addr().(*net.TCPAddr).Port, kind}, wrap.raw) {
			e.mu.Unlock()
			return errHandoff
		}
	}
	e.mu.Unlock()
	if len(sockets) == 0 || writeLocal(ch, &state) != nil {
		return errHandoff
	}
	for _, s := range sockets {
		file, err := s.File()
		if err != nil {
			return err
		}
		err = sendFile(ch, file)
		file.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

type oldGeneration struct {
	legacy     bool
	legacyAuth map[uint][32]byte
	ch         *net.UnixConn
	ports      syncReq
	auth       [32]byte
	changes    chan drainRequest
	sockets    map[socketKey]*os.File
	gate       chan struct{}
	active     atomic.Int64
	// 串行化验证、提交和撤权与旧进程的消息。
	mu        sync.Mutex
	committed bool
}

func inheritListeners(t *upgradeTrial, base string) (*oldGeneration, *tls.Certificate, error) {
	syscall.CloseOnExec(6)
	ch, err := unixChannel(os.NewFile(6, "handoff"))
	if err != nil {
		return nil, nil, err
	}
	return readInherited(ch, t, base)
}

func readInherited(ch *net.UnixConn, t *upgradeTrial, base string) (*oldGeneration, *tls.Certificate, error) {
	ch.SetDeadline(time.Now().Add(15 * time.Second))
	var data localState
	if readLocal(ch, &data) != nil || data.ID != t.ID || data.UID != t.UID || data.Config != t.Config || data.Base != base || len(data.Sockets) == 0 {
		return nil, nil, errHandoff
	}
	cert, err := x509.ParseCertificate(data.Cert)
	if err != nil || time.Now().Before(cert.NotBefore) || !time.Now().Before(cert.NotAfter) {
		return nil, nil, errHandoff
	}
	key, err := x509.ParseECPrivateKey(data.Key)
	if err != nil || !key.PublicKey.Equal(cert.PublicKey) {
		return nil, nil, errHandoff
	}
	old := &oldGeneration{legacy: !data.DrainV2, auth: data.Auth, changes: make(chan drainRequest, 4), ch: ch, ports: data.Ports, sockets: make(map[socketKey]*os.File), gate: make(chan struct{})}
	old.active.Store(data.Active)
	ok := false
	defer func() {
		if !ok {
			for _, f := range old.sockets {
				f.Close()
			}
		}
	}()
	for _, k := range data.Sockets {
		f, err := receiveFile(ch)
		if err != nil || old.sockets[k] != nil {
			if f != nil {
				f.Close()
			}
			return nil, nil, errHandoff
		}
		old.sockets[k] = f
	}
	ok = true
	ch.SetDeadline(time.Time{})
	return old, &tls.Certificate{Certificate: [][]byte{data.Cert}, PrivateKey: key, Leaf: cert}, nil
}

// 监听描述符保留内核的握手队列。提交前只创建 Go 监听对象，不读任何业务数据。
func (g *oldGeneration) remaining() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.sockets)
}

func (g *oldGeneration) take(k socketKey) *os.File {
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.sockets[k]
	if f == nil && k.Rule == 0 && k.Port == 0 {
		for key, fd := range g.sockets {
			if key.Rule == 0 && key.Kind == k.Kind && key.Host == k.Host {
				k, f = key, fd
				break
			}
		}
	}
	delete(g.sockets, k)
	return f
}
func (g *oldGeneration) tcp(k socketKey) (net.Listener, error) {
	if g == nil {
		return net.Listen("tcp", net.JoinHostPort(k.Host, fmt.Sprint(k.Port)))
	}
	file := g.take(k)
	if file == nil {
		return nil, errHandoff
	}
	defer file.Close()
	return net.FileListener(file)
}
func (g *oldGeneration) udp(k socketKey) (net.PacketConn, error) {
	if g == nil {
		return net.ListenPacket("udp", net.JoinHostPort(k.Host, fmt.Sprint(k.Port)))
	}
	file := g.take(k)
	if file == nil {
		return nil, errHandoff
	}
	defer file.Close()
	return net.FilePacketConn(file)
}
func (g *oldGeneration) wait() {
	if g != nil {
		<-g.gate
	}
}

// 出口的 TLS 握手和 HTTP 劫持均在计数范围内，不能只看已进入 relay 的流。
type exportableListener struct {
	net.Listener
	raw *net.TCPListener
}
type countedListener struct {
	*net.TCPListener
	pending *atomic.Int64
}
type countedSocket struct {
	*net.TCPConn
	pending *atomic.Int64
	once    sync.Once
}

func (l *countedListener) Accept() (net.Conn, error) {
	c, err := l.AcceptTCP()
	if err != nil {
		return nil, err
	}
	l.pending.Add(1)
	return &countedSocket{TCPConn: c, pending: l.pending}, nil
}
func (c *countedSocket) Close() error {
	err := c.TCPConn.Close()
	c.once.Do(func() { c.pending.Add(-1) })
	return err
}
