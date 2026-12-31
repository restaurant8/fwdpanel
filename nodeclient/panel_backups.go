package main

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

const maxPanelBackups = 5

type panelBackups struct {
	Revision uint64   `json:"revision"`
	URLs     []string `json:"urls"`
	Key      string   `json:"key,omitempty"`
}

type backupReport struct {
	Primary   string   `json:"primary"`
	Revision  uint64   `json:"revision"`
	Ready     []string `json:"ready,omitempty"`
	Failed    []string `json:"failed,omitempty"`
	SaveError bool     `json:"save_error,omitempty"`
}

type savedBackups struct {
	panelBackups
	Active string
	Role   string
}

// Only the main sync loop modifies this state. The permanent migration record
// remains readable by 0.19.0, even while this node is on a temporary route.
type backupState struct {
	primary, path string
	cipher        cipher.AEAD
	savedBackups
	saveError                                 bool
	failures                                  int
	wsDown, nextReturn, retryAfter, warmAfter time.Time
	homePass                                  bool
	checked                                   chan backupReport
	ready, failed                             []string
	cancel                                    context.CancelFunc
}

func (a *panelAddress) home() string {
	if a.backup != nil {
		return a.backup.primary
	}
	return a.origin
}

func validBackupList(info panelBackups) bool {
	if len(info.URLs) > maxPanelBackups || len(info.URLs) > 0 && !moveFieldOK(info.Key) {
		return false
	}
	for i, u := range info.URLs {
		if u == "" || panelOrigin(u, true) != u || slices.Contains(info.URLs[:i], u) {
			return false
		}
	}
	return true
}

func (a *panelAddress) initBackups(token, uid string, restore bool) {
	if a.backup != nil {
		a.backup.cancelWarm()
	}
	a.backup = nil
	if a.status == "manual" || a.path == "" || panelOrigin(a.base, true) == "" {
		return
	}
	crypt, err := nodeFileCipher("fwdpanel/backup-store/v1", token, a.origin, uid)
	if err != nil {
		log.Print("无法启用备用通信地址")
		return
	}
	b := &backupState{primary: a.origin, path: strings.TrimSuffix(a.path, ".panel") + ".fallback", cipher: crypt}
	b.Active = a.origin
	a.backup = b
	if !restore {
		b.clearFile()
		return
	}
	data, err := readPrivateNodeFile(b.path, 8192)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	b.saveError = true
	if err != nil {
		log.Print("备用通信地址文件不可用，忽略备用配置")
		return
	}
	raw, err := crypt.Open(nil, nil, data, nil)
	var record savedBackups
	if err != nil || json.Unmarshal(raw, &record) != nil || !validBackupList(record.panelBackups) ||
		len(record.URLs) == 0 || (record.Active != b.primary && !slices.Contains(record.URLs, record.Active)) ||
		(record.Role != "in" && record.Role != "out" && record.Role != "monitor" && record.Role != "chain") {
		log.Print("备用通信地址文件校验失败，忽略备用配置")
		return
	}
	b.savedBackups = record
	b.saveError = false
	if b.Active != b.primary {
		a.base, a.origin = b.Active, b.Active
		b.nextReturn = time.Now().Add(30 * time.Second)
	}
}

func (b *backupState) clearFile() {
	// Use the same ownership, link count and mode checks as the recovery file.
	s := recoveryStore{path: b.path}
	s.discard()
	_, err := os.Lstat(b.path)
	b.saveError = !errors.Is(err, os.ErrNotExist)
}

func (b *backupState) persist() {
	if len(b.URLs) == 0 {
		b.clearFile()
		return
	}
	r := b.savedBackups
	// A removed standby may still be reachable while the primary is down,
	// but must never be dialled on a subsequent cold start.
	if !slices.Contains(b.URLs, r.Active) {
		r.Active = b.primary
	}
	raw, err := json.Marshal(r)
	if err == nil {
		err = writeRecovery(b.path, b.cipher.Seal(nil, nil, raw, nil))
	}
	if err != nil && !b.saveError {
		log.Print("备用地址保存失败，当前进程内仍可使用")
	}
	b.saveError = err != nil
}

func (b *backupState) cancelWarm() {
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
	}
	b.checked = nil
	b.warmAfter = time.Time{}
}

func (b *backupState) update(offer *panelBackups, role string) {
	if b == nil || offer == nil {
		return
	}
	if !validBackupList(*offer) {
		log.Print("忽略格式错误的备用通信地址列表")
		return
	}
	next := *offer
	next.URLs = slices.DeleteFunc(slices.Clone(offer.URLs), func(url string) bool { return url == b.primary })
	if len(next.URLs) == 0 {
		// Keep the old pinned key in memory until we can return home.
		if b.Active == b.primary {
			next.Key = ""
		} else {
			next.Key = b.Key
		}
	}
	changed := !slices.Equal(next.URLs, b.URLs) || next.Key != b.Key
	save := changed || b.saveError || len(next.URLs) > 0 && (b.Role != role || b.Revision != next.Revision)
	if changed {
		b.cancelWarm()
		b.ready, b.failed = nil, nil
		b.retryAfter = time.Time{}
		if b.Active != b.primary && !slices.Contains(next.URLs, b.Active) {
			b.nextReturn = time.Time{}
		}
	}
	b.panelBackups = next
	b.Role = role
	if save {
		b.persist()
	}
}

func (b *backupState) report() *backupReport {
	if b == nil {
		return nil
	}
	if b.checked != nil {
		select {
		case checks := <-b.checked:
			b.ready, b.failed = checks.Ready, checks.Failed
			b.checked = nil
			b.cancel()
			b.cancel = nil
			if len(b.failed) > 0 {
				b.warmAfter = time.Now().Add(time.Minute)
			}
		default:
		}
	}
	return &backupReport{Primary: b.primary, Revision: b.Revision, Ready: b.ready, Failed: b.failed, SaveError: b.saveError}
}

func (b *backupState) enabled() bool {
	return b != nil && b.Key != "" && (len(b.URLs) > 0 || b.Active != b.primary)
}

var errBackupIdentity = errors.New("备用通信地址未通过面板身份验证")

// Each proof is fresh and bound to the requested HTTPS origin and its role.
// It can be obtained without contacting the failed primary or sending a token.
func provePanel(ctx context.Context, client *http.Client, host, key string, home bool) error {
	if host == "" || panelOrigin(host, true) != host || !moveFieldOK(key) {
		return errBackupIdentity
	}
	nonce := make([]byte, 32)
	rand.Read(nonce)
	challenge := hex.EncodeToString(nonce)
	payload, _ := json.Marshal(struct {
		Challenge string `json:"challenge"`
		Home      bool   `json:"home,omitempty"`
	}{challenge, home})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/api/v1/node/check-backup", bytes.NewReader(payload))
	if err != nil {
		return errBackupIdentity
	}
	req.Header.Set("Content-Type", "application/json")
	test := *client
	test.Timeout = 4 * time.Second
	test.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := test.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 {
		return errBackupIdentity
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == 408 || resp.StatusCode == 429 || resp.StatusCode >= 500 && resp.StatusCode < 600 {
			return syncStatus(resp.StatusCode)
		}
		return errBackupIdentity
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
	var proof struct {
		Signature string `json:"signature"`
	}
	if err != nil || len(data) > 1024 || json.Unmarshal(data, &proof) != nil {
		return errBackupIdentity
	}
	sig, err := hex.DecodeString(proof.Signature)
	pub, _ := hex.DecodeString(key)
	role := "standby"
	if home {
		role = "home"
	}
	if err != nil || !ed25519.Verify(pub, []byte("fwdpanel/backup/v1\x00"+role+"\x00"+host+"\x00"+challenge), sig) {
		return errBackupIdentity
	}
	return nil
}

type backupCheck struct {
	client                   *http.Client
	key, primary, token, uid string
}

func (v backupCheck) check(ctx context.Context, url string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	home := url == v.primary
	if provePanel(ctx, v.client, url, v.key, home) != nil {
		return false
	}
	mode := "standby"
	if home {
		mode = "home"
	}
	return verifyControlContext(ctx, v.client, url, v.token, v.uid, mode)
}

// At most five candidates. Probe concurrently, consume results in configured
// priority order, and only ever trial-sync one candidate at a time.
func (v backupCheck) probes(ctx context.Context, urls []string) []chan bool {
	result := make([]chan bool, len(urls))
	for i, url := range urls {
		result[i] = make(chan bool, 1)
		go func() { result[i] <- v.check(ctx, url) }()
	}
	return result
}

func (b *backupState) warm(c *control, client *http.Client, now time.Time) {
	if !b.enabled() || b.checked != nil || now.Before(b.warmAfter) {
		return
	}
	b.warmAfter = now.Add(5 * time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	done := make(chan backupReport, 1)
	b.checked = done
	v := backupCheck{client, b.Key, b.primary, c.token, c.uid}
	urls := slices.Clone(b.URLs)
	go func() {
		var result backupReport
		for i, ch := range v.probes(ctx, urls) {
			if <-ch {
				result.Ready = append(result.Ready, urls[i])
			} else {
				result.Failed = append(result.Failed, urls[i])
			}
		}
		if ctx.Err() == nil {
			done <- result
			notifyService(c.nudge)
		}
	}()
}

// Only retry a known route after verifying it on a fresh start or after an outage.
func (a *panelAddress) sync(client *http.Client, token string, req *syncReq, first bool) (*syncResp, error) {
	b := a.backup
	if b.enabled() && (first || b.failures > 0 || !req.Heartbeat) {
		if err := provePanel(context.Background(), client, b.Active, b.Key, b.Active == b.primary); err != nil {
			return nil, err
		}
	}
	return doSync(client, a.base+syncPath, token, req)
}

// A live node tolerates one failed synchronization. A cold start on an
// unreachable address can immediately try the already provisioned routes.
func (b *backupState) choices(now time.Time, first, started, connected bool, err error) ([]string, bool) {
	if !b.enabled() {
		return nil, false
	}
	if syncRejected(err) {
		b.cancelWarm()
		b.clearFile()
		b.URLs = nil
		b.Key = ""
		b.failures = 0
		return nil, false
	}
	if err != nil {
		b.failures++
		b.homePass = false
		if b.failures == 1 && !first {
			return nil, false
		}
	} else {
		b.failures = 0
		if !started || connected {
			b.wsDown = time.Time{}
		} else if b.wsDown.IsZero() {
			b.wsDown = now
		}
	}
	if now.Before(b.retryAfter) {
		return nil, false
	}
	onBackup := b.Active != b.primary
	removed := onBackup && !slices.Contains(b.URLs, b.Active)
	if err != nil || removed || !b.wsDown.IsZero() && now.Sub(b.wsDown) >= 12*time.Second {
		targets := make([]string, 0, maxPanelBackups+1)
		if onBackup {
			targets = append(targets, b.primary)
		}
		for _, u := range b.URLs {
			if u != b.Active {
				targets = append(targets, u)
			}
		}
		return targets, false
	}
	if onBackup && !now.Before(b.nextReturn) {
		return []string{b.primary}, true
	}
	return nil, false
}

func (a *panelAddress) tryBackups(c *control, client *http.Client, req *syncReq, now, deadline time.Time, first, started bool, syncErr error) *syncResp {
	b := a.backup
	targets, returning := b.choices(now, first, started, c.connected(), syncErr)
	if len(targets) == 0 || !c.maintenance.TryLock() {
		return nil
	}
	defer c.maintenance.Unlock()
	if c.uninstallInProgress() || c.service != nil && c.service.verifying() {
		return nil
	}
	if returning {
		b.nextReturn = now.Add(20 * time.Second)
	} else {
		b.homePass = false
		b.retryAfter = now.Add(8 * time.Second)
	}
	limit := now.Add(10 * time.Second)
	if !deadline.IsZero() && deadline.Before(limit) {
		limit = deadline
	}
	ctx, cancel := context.WithDeadline(context.Background(), limit)
	defer cancel()
	v := backupCheck{client, b.Key, b.primary, c.token, c.uid}
	for i, ok := range v.probes(ctx, targets) {
		if !<-ok || ctx.Err() != nil {
			continue
		}
		target := targets[i]
		if returning && !b.homePass {
			b.homePass = true
			return nil
		}
		trial := *req
		trial.Traffic, trial.TrafficID = nil, ""
		trial.PanelMoveStatus = "pending"
		test := *client
		test.Timeout = 4 * time.Second
		test.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		next, err := doSyncContext(ctx, &test, target+syncPath, c.token, &trial)
		if err != nil || next.Type != b.Role {
			continue
		}
		if next.PanelBackups == nil || !validBackupList(*next.PanelBackups) ||
			(target != b.primary && (!slices.Contains(next.PanelBackups.URLs, target) || next.PanelBackups.Key != b.Key)) {
			continue
		}
		next.PanelMove = nil // Re-evaluate pending permanent changes on the new route.
		b.cancelWarm()
		b.homePass, b.failures = false, 0
		b.wsDown, b.retryAfter = time.Time{}, time.Time{}
		b.nextReturn = now.Add(30 * time.Second)
		a.base, a.origin, b.Active = target, target, target
		b.update(next.PanelBackups, next.Type)
		b.persist()
		c.setBackupGuard(b, client)
		c.switchPanel(target)
		client.CloseIdleConnections()
		if target == b.primary {
			log.Print("主通信地址验证通过，已切回主地址")
		} else {
			log.Print("当前通信地址不可用，已切换至验证通过的备用地址")
		}
		return next
	}
	if returning {
		b.homePass = false
	}
	return nil
}
