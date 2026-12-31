package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// 只保存已认证面板确认的转发配置。快照不包含控制命令、运行时统计、
// 面板全局调度提示或心跳。过期时间从最后一次写入起算，离线恢复不能续期。
const (
	recoveryVersion = "fwdpanel/node-recovery/v1"
	recoveryMaxSize = 32 << 20
	maxRecoveryTTL  = 7 * 24 * time.Hour
)

var errRecoveryInvalid = errors.New("节点恢复文件无效，可能已损坏或对接参数已变更")
var errRecoveryExpired = errors.New("节点恢复文件已过期或系统时间异常")
var errRecoveryUnsafe = errors.New("节点恢复文件须是当前用户独占的普通文件，权限应为 0600")

type recoveryRecord struct {
	Written     time.Time
	TTL         time.Duration
	Config      syncResp
	Ports       map[string]int
	Certificate []byte
	PrivateKey  []byte
}

type recoveredNode struct {
	config   *syncResp
	ports    map[string]int
	identity *tls.Certificate
	until    time.Time
}

// 仅冷启动恢复的监听有期限。主同步可能在验证备用地址或等待网络，
// 到期停用不得等到主循环下一轮，也不得误停刚获新授权的监听。
type recoveryLease struct {
	until time.Time
	timer *time.Timer
	done  chan struct{}
}

func (c *control) expireRecoveryAt(until time.Time, store *recoveryStore) recoveryLease {
	done := make(chan struct{})
	timer := time.AfterFunc(time.Until(until), func() {
		defer close(done)
		c.stopForwarding()
		store.discard()
		log.Print("面板失联期间的恢复配置已过期，已停止恢复的监听并继续尝试同步")
	})
	return recoveryLease{until: until, timer: timer, done: done}
}

// 仅主循环调用。若到期清理已经开始，等它退出后才能应用新规则、替换快照。
func (l *recoveryLease) cancel() {
	if l.timer == nil {
		return
	}
	if !l.timer.Stop() {
		<-l.done
	}
	*l = recoveryLease{}
}

// 主同步循环和到期回调串行访问。快照身份绑定中不使用代理地址，切换通信代理不应导致
// 已合法取得的转发配置失效。面板、令牌、节点 ID、角色和监听配置必须一致。
type recoveryStore struct {
	path    string
	ttl     time.Duration
	aead    cipher.AEAD
	digest  [sha256.Size]byte
	refresh time.Time
}

func recoveryScope(outbound, checkRole bool, rev int, local json.RawMessage) string {
	// nodePorts 字段均未导出。显式包含本地/公告端口及绑定条件，避免变更后误用旧端口。
	return fmt.Sprintf("%#v/%d/%d/%t/%t/%q/%q/%s", ports, localTunnelPort, rev, outbound,
		checkRole, env.bindInbound, tunnelBindHost(), local)
}

func newRecoveryStore(idFile, panel, token, uid, scope string, ttl time.Duration) (*recoveryStore, error) {
	if ttl < 0 || ttl > maxRecoveryTTL {
		return nil, errors.New("recovery-ttl 需为 0 到 168h 的时长，例如 24h，0 表示关闭")
	}
	if idFile == "" || idFile == os.DevNull {
		return nil, nil
	}
	s := &recoveryStore{path: idFile + ".recovery", ttl: ttl}
	if ttl == 0 {
		s.discard()
		return nil, nil
	}
	if !trustedIdentitySource(panel) {
		return nil, nil
	}
	var err error
	s.aead, err = nodeFileCipher(recoveryVersion, token, panel, uid, scope)
	return s, err
}

func nodeFileCipher(purpose, token string, params ...string) (cipher.AEAD, error) {
	binding, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, []byte(token), binding, purpose, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func recoveryFileOK(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && info.Mode().Perm() == 0600 &&
		st.Uid == uint32(os.Geteuid()) && st.Nlink == 1
}

func (s *recoveryStore) discard() {
	if s == nil {
		return
	}
	s.refresh = time.Time{}
	info, err := os.Lstat(s.path)
	if err == nil {
		if !recoveryFileOK(info) {
			err = errRecoveryUnsafe
		} else {
			err = os.Remove(s.path)
			if err == nil {
				syncRecoveryDir(filepath.Dir(s.path))
			}
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("无法移除节点恢复文件: %v", err)
	}
}

func (s *recoveryStore) load(now time.Time) (*recoveredNode, error) {
	if s == nil {
		return nil, nil
	}
	raw, err := readPrivateNodeFile(s.path, recoveryMaxSize)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	plain, err := s.aead.Open(nil, nil, raw, nil)
	if err != nil {
		return nil, errRecoveryInvalid
	}
	var r recoveryRecord
	if json.Unmarshal(plain, &r) != nil || !recoverable(&r.Config) {
		return nil, errRecoveryInvalid
	}
	// 配置有效期调长不可复活已过期的快照。启动时同时转换成单调时钟期限。
	remaining := min(s.ttl, r.TTL) - now.Sub(r.Written)
	if r.Written.After(now) || remaining <= 0 || r.TTL <= 0 || r.TTL > maxRecoveryTTL {
		return nil, errRecoveryExpired
	}
	cert, err := x509.ParseCertificate(r.Certificate)
	if err != nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return nil, errRecoveryInvalid
	}
	remaining = min(remaining, cert.NotAfter.Sub(now))
	key, err := x509.ParseECPrivateKey(r.PrivateKey)
	if err != nil || !key.PublicKey.Equal(cert.PublicKey) {
		return nil, errRecoveryInvalid
	}
	identity := &tls.Certificate{Certificate: [][]byte{r.Certificate}, PrivateKey: key, Leaf: cert}
	r.Config.PanelMove = nil
	r.Config.PanelBackups = nil
	r.Config.bindTLS()
	return &recoveredNode{config: &r.Config, identity: identity, ports: r.Ports, until: now.Add(remaining)}, nil
}

// 公网端口可能与本机端口不同。仅把上次实际监听的端口作为动态端口的优先候选，
// 由已有监听逻辑优先处理固定端口、冲突回退和 UDP 独立监听。
func (e *egress) localPorts() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := map[string]int{}
	for kind, listener := range e.listeners {
		p[kind] = listener.Addr().(*net.TCPAddr).Port
	}
	if e.udpPort > 0 {
		p["udp"] = e.udpPort
	}
	return p
}

func recoverable(r *syncResp) bool {
	if r == nil || len(r.Rules) == 0 || (r.Type != "in" && r.Type != "out") {
		return false
	}
	if r.Type == "out" {
		switch r.TunnelProto {
		case "", "tls", "tls_simple", "ws", "http", "direct":
		default:
			return false
		}
		if r.TunnelKey == "" || r.TunnelPort < 0 || r.TunnelPort > 65535 {
			return false
		}
	}
	for i := range r.Rules {
		rule := &r.Rules[i]
		if rule.ID == 0 || len(rule.Targets) == 0 ||
			(r.Type == "in" && (rule.ListenPort < 1 || rule.ListenPort > 65535)) {
			return false
		}
	}
	return true
}

func (s *recoveryStore) save(now time.Time, resp *syncResp, identity *tls.Certificate, out *egress) error {
	if s == nil {
		return nil
	}
	if !recoverable(resp) {
		// 空规则、改为监控等也是权威结果，不能再恢复之前的转发授权。
		s.discard()
		return nil
	}
	key, ok := identity.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return errRecoveryInvalid
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	record := recoveryRecord{
		TTL: s.ttl, Config: *resp, Certificate: identity.Leaf.Raw, PrivateKey: der,
	}
	record.Config.Global, record.Config.GlobalTTL, record.Config.Interval = nil, 0, 0
	record.Config.PanelMove = nil
	record.Config.PanelBackups = nil
	if resp.Type == "out" {
		record.Ports = out.localPorts()
	}
	// 规则、指纹或端口变化立刻写盘。普通心跳只定期刷新，避免热路径上反复 fsync。
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if sum == s.digest && now.Before(s.refresh) {
		return nil
	}
	record.Written = now.UTC()
	data, err = json.Marshal(record)
	if err != nil {
		return err
	}
	if len(data)+s.aead.Overhead() > recoveryMaxSize {
		return errors.New("节点恢复配置超过 32 MiB")
	}
	if err = writeRecovery(s.path, s.aead.Seal(nil, nil, data, nil)); err != nil {
		return err
	}
	s.refresh, s.digest = now.Add(min(time.Minute, s.ttl/4)), sum
	return nil
}

func readPrivateNodeFile(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !recoveryFileOK(info) {
		return nil, errRecoveryUnsafe
	}
	if info.Size() > limit {
		return nil, errRecoveryInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errRecoveryInvalid
	}
	return raw, nil
}

func writeRecovery(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil {
		if !recoveryFileOK(info) {
			return errRecoveryUnsafe
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".node-recovery-*")
	if err != nil {
		return err
	}
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
		return err
	}
	syncRecoveryDir(dir)
	return nil
}

// 持久化目录项，尽量降低意外断电时旧授权重新出现的风险。
// 不支持目录 fsync 的文件系统仍保留已经原子替换的新文件。
func syncRecoveryDir(dir string) {
	if f, err := os.Open(dir); err == nil {
		f.Sync()
		f.Close()
	}
}

// 不回显上游正文。HTTP 代理或不受信的错误页可能含有节点对接密钥。
type syncStatus int

func (s syncStatus) Error() string { return fmt.Sprintf("面板返回 %d", s) }

func syncRejected(err error) bool {
	var status syncStatus
	if !errors.As(err, &status) {
		return false
	}
	switch status {
	case 400, 401, 403, 410:
		return true
	}
	return false
}

func temporarySyncFailure(err error) bool {
	if err == nil {
		return false
	}
	var status syncStatus
	if errors.As(err, &status) {
		return status == 408 || status == 429 || status >= 500 && status < 600
	}
	var verification *tls.CertificateVerificationError
	if errors.As(err, &verification) {
		return false
	}
	var dns *net.DNSError
	var timeout net.Error
	return errors.Is(err, errPanelProxyUnavailable) || errors.As(err, &dns) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ENETDOWN) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.As(err, &timeout) && timeout.Timeout() ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
