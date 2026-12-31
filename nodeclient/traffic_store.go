package main

import (
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"time"
)

// 同一个进程只有同步循环会写此文件。转发线程仍只在内存中累加。
// 面板地址允许切换，因此和恢复配置不同，结算只绑定节点 UID 与对接密钥。
type trafficStore struct {
	path    string
	key     cipher.AEAD
	savedID string
	hasNext bool
}
type pendingTraffic struct {
	ID          string
	Batch, Next map[uint]int64
	Written     time.Time
}

func newTrafficStore(idFile, token, uid string) *trafficStore {
	if idFile == "" || idFile == os.DevNull {
		return nil
	}
	key, err := nodeFileCipher("fwdpanel/traffic/v1", token, uid)
	if err != nil {
		return nil
	}
	return &trafficStore{path: idFile + ".traffic", key: key}
}
func (s *trafficStore) restore() error {
	if s == nil {
		return nil
	}
	b, err := readPrivateNodeFile(s.path, 8<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := s.key.Open(nil, nil, b, nil)
	if err != nil {
		return err
	}
	var p pendingTraffic
	if json.Unmarshal(data, &p) != nil || len(p.ID) != 48 || len(p.Batch) == 0 || time.Since(p.Written) >= 29*24*time.Hour {
		return errRecoveryInvalid
	}
	if _, err := hex.DecodeString(p.ID); err != nil {
		return err
	}
	trafficMu.Lock()
	defer trafficMu.Unlock()
	if trafficID != "" {
		return errRecoveryInvalid
	}
	inflightTraffic, trafficID = p.Batch, p.ID
	for id, n := range p.Next {
		traffic[id] += n
	}
	return nil
}
func (s *trafficStore) checkpoint(req *syncReq) error {
	if s == nil || req.TrafficID == "" {
		return nil
	}
	trafficMu.Lock()
	next := maps.Clone(traffic)
	trafficMu.Unlock()
	record := pendingTraffic{req.TrafficID, req.Traffic, next, time.Now().UTC()}
	raw, err := json.Marshal(record)
	if err != nil || len(raw)+s.key.Overhead() > 8<<20 {
		return errRecoveryInvalid
	}
	if err := writeRecovery(s.path, s.key.Seal(nil, nil, raw, nil)); err != nil {
		return err
	}
	s.savedID, s.hasNext = req.TrafficID, len(next) > 0
	return nil
}

// 留有下一批时先保留完整文件，重启后由面板对首批幂等确认。下轮快照再整体替换。
func (s *trafficStore) ack(id string) {
	if s == nil || id == "" || s.savedID != id || s.hasNext {
		return
	}
	if info, err := os.Lstat(s.path); err == nil && recoveryFileOK(info) {
		_ = os.Remove(s.path)
	}
	s.savedID = ""
}
