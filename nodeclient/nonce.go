package main

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// 新版明文隧道使用带签名的随机数，旧面板或混合组仍使用旧握手。
// 仅在签名通过后写入，保留至该时间戳不再有效。满时拒绝新请求，不淘汰仍可重放的记录。
type helloNonce [16]byte

func freshNonce() string {
	var v helloNonce
	rand.Read(v[:])
	return hex.EncodeToString(v[:])
}

type nonceCache struct {
	sync.Mutex
	limit   int
	seen    map[helloNonce]struct{}
	expiry  map[int64][]helloNonce
	checked int64
}

var plaintextNonces = nonceCache{limit: int(min(1<<22, max(1<<14, udpResources.max.bytes/160)))}

func (c *nonceCache) accept(value string, ts int64) bool {
	var key helloNonce
	if len(value) != hex.EncodedLen(len(key)) {
		return false
	}
	if _, err := hex.Decode(key[:], []byte(value)); err != nil {
		return false
	}
	c.Lock()
	defer c.Unlock()
	now := time.Now().Unix()
	if ts < now-helloMaxSkew || ts > now+helloMaxSkew {
		return false
	}
	if c.seen == nil {
		c.seen = make(map[helloNonce]struct{})
		c.expiry = make(map[int64][]helloNonce)
	}
	if now != c.checked {
		for expires, keys := range c.expiry {
			if expires >= now {
				continue
			}
			for _, k := range keys {
				delete(c.seen, k)
			}
			delete(c.expiry, expires)
		}
		c.checked = now
	}
	if _, ok := c.seen[key]; ok || len(c.seen) >= c.limit {
		return false
	}
	c.seen[key] = struct{}{}
	expires := ts + helloMaxSkew
	c.expiry[expires] = append(c.expiry[expires], key)
	return true
}

func (o *outCfg) signPlaintext() bool {
	return o.NonceHello && !o.Reverse && !tlsProtocol(o.Proto)
}
