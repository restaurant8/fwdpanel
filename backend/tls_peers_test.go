package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func pinFixture(t *testing.T, values ...any) {
	t.Helper()
	for _, v := range values {
		if err := db.Create(v).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func requirePeerPins(t *testing.T, resp syncResp, want map[uint]map[uint]string) {
	t.Helper()
	if !maps.EqualFunc(resp.TLSPeers, want, maps.Equal[map[uint]string, map[uint]string]) {
		t.Fatalf("unexpected peer scope, got groups %v, want %v", slices.Collect(maps.Keys(resp.TLSPeers)), slices.Collect(maps.Keys(want)))
	}
}

func TestTLSPinRegistration(t *testing.T) {
	u := sampleDB(t)
	for _, bad := range []string{strings.Repeat("0", 64), strings.Repeat("a", 63), strings.Repeat("a", 65), strings.Repeat("A", 64), strings.Repeat("g", 64), " " + strings.Repeat("b", 63)} {
		syncNodeForTest(t, "fixture", syncReq{UID: "rejected", TLSSPKI: bad}, 400)
	}
	var count int64
	if err := db.Model(&Node{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("bad pin registered a node", err, count)
	}
	in := syncReq{UID: "worker", TLSSPKI: strings.Repeat("a", 64)}
	syncNodeForTest(t, "bad-token", in, 401)
	syncNodeForTest(t, "fixture", in, 200)
	var previous Node
	if err := db.Where("uid = ?", in.UID).First(&previous).Error; err != nil || previous.TLSSPKI != in.TLSSPKI {
		t.Fatal("missing registration", err)
	}
	w := request(t, u, handleAdminListNodes, "GET", "")
	if w.Code != 200 || strings.Contains(w.Body.String(), in.TLSSPKI) || strings.Contains(w.Body.String(), "tls_spki") {
		t.Fatal("node list exposed registration")
	}
	for _, pin := range []string{strings.Repeat("b", 64), ""} {
		in.TLSSPKI = pin
		syncNodeForTest(t, "fixture", in, 200)
		var current Node
		if err := db.First(&current, previous.ID).Error; err != nil || current.TLSSPKI != pin {
			t.Fatal("pin rotation or legacy downgrade failed", err)
		}
		if !nodeRouteChanged(&DeviceGroup{Type: GroupIn}, &previous, &current) || !nodeRouteChanged(&DeviceGroup{Type: GroupOut}, &previous, &current) {
			t.Fatal("peer change did not request a resync")
		}
		previous = current
	}
}

func TestTLSPeerScopeAndHops(t *testing.T) {
	u := sampleDB(t)
	in, primary, backup := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)
	last, mid, unrelated := strings.Repeat("5", 64), strings.Repeat("6", 64), strings.Repeat("7", 64)
	pinFixture(t,
		&DeviceGroup{ID: 2, Type: GroupOut, Token: "primary", FailoverGroupID: 3},
		&DeviceGroup{ID: 3, Type: GroupOut, Token: "backup"},
		&DeviceGroup{ID: 4, Type: GroupChain, Token: "chain", Hops: "2,6,5"},
		&DeviceGroup{ID: 5, Type: GroupOut, Token: "last", Config: `{"connect_type":"static","connect_address":"edge.test","connect_port":443}`},
		&DeviceGroup{ID: 6, Type: GroupOut, Token: "mid"},
		&DeviceGroup{ID: 7, Type: GroupOut, Token: "unauthorized", AllowGroups: "1234"},
		&DeviceGroup{ID: 8, Type: GroupOut, Token: "direct", TunnelProto: "direct"},
		&Node{ID: 101, UID: "entry", GroupID: 1, TLSSPKI: in},
		&Node{ID: 102, UID: "primary", GroupID: 2, TLSSPKI: primary, TunnelPort: 12345, Advertise: "primary.test", LastSeen: time.Now()},
		&Node{ID: 103, UID: "backup", GroupID: 3, TLSSPKI: backup, TunnelPort: 12349, UDPPort: 12350, Advertise: "standby.test", LastSeen: time.Now()},
		&Node{ID: 105, UID: "last", GroupID: 5, TLSSPKI: last},
		&Node{ID: 106, UID: "mid", GroupID: 6, TLSSPKI: mid},
		&Node{ID: 107, UID: "unrelated", GroupID: 7, TLSSPKI: unrelated},
		&Node{ID: 108, UID: "direct", GroupID: 8, TLSSPKI: strings.Repeat("8", 64)},
		&Node{ID: 109, UID: "legacy", GroupID: 2},
		&Node{ID: 110, UID: "invalid", GroupID: 2, TLSSPKI: "broken"},
	)
	for _, id := range []uint{2, 4, 7, 8} {
		pinFixture(t, &Rule{ID: id, UserID: u.ID, InGroupID: 1, OutGroupID: id, ListenPort: int(id) + 2000, Targets: "edge.test:443"})
	}
	sync := func(tok, uid, pin string) syncResp {
		t.Helper()
		return syncNodeForTest(t, tok, syncReq{UID: uid, TLSSPKI: pin}, 200)
	}
	src := sync("fixture", "entry", in)
	requirePeerPins(t, src, map[uint]map[uint]string{2: {102: primary}, 3: {103: backup}})
	if len(src.Rules) != 3 {
		t.Fatal("unrelated rule returned")
	}
	for _, rule := range src.Rules {
		if rule.TLSFromGroup != 0 || (rule.ID == 2 && (!slices.Equal(rule.Out.NodeIDs, []uint{102}) || rule.Out.Fallback == nil)) {
			t.Fatal("wrong ingress peer list")
		}
	}
	for _, r := range src.Rules {
		if r.ID == 2 && (len(r.Out.Fallback.Addrs) != 1 || len(r.Out.Fallback.UDPAddrs) != 0) {
			t.Fatal("TLS fallback must remain available for authenticated UDP over TCP")
		}
	}
	first := sync("primary", "primary", primary)
	requirePeerPins(t, first, map[uint]map[uint]string{1: {101: in}, 6: {106: mid}})
	if len(first.Rules) != 2 || first.Rules[0].TLSFromGroup != 1 || first.Rules[1].TLSFromGroup != 1 {
		t.Fatal("first hop must accept only the entry group")
	}
	standby := sync("backup", "backup", backup)
	requirePeerPins(t, standby, map[uint]map[uint]string{1: {101: in}})
	if len(standby.Rules) != 1 || standby.Rules[0].ID != 2 || standby.Rules[0].TLSFromGroup != 1 {
		t.Fatal("unexpected backup peer")
	}
	middle := sync("mid", "mid", mid)
	requirePeerPins(t, middle, map[uint]map[uint]string{2: {102: primary}, 5: {105: last}})
	if len(middle.Rules) != 1 || middle.Rules[0].TLSFromGroup != 2 || !slices.Equal(middle.Rules[0].Next.NodeIDs, []uint{0}) {
		t.Fatal("middle hop pins or static address lost")
	}
	end := sync("last", "last", last)
	requirePeerPins(t, end, map[uint]map[uint]string{6: {106: mid}})
	if len(end.Rules) != 1 || end.Rules[0].TLSFromGroup != 6 || end.Rules[0].Next != nil {
		t.Fatal("incorrect final peer")
	}
	plain := sync("direct", "direct", strings.Repeat("8", 64))
	if len(plain.TLSPeers) != 0 || len(plain.Rules) != 1 || plain.Rules[0].TLSFromGroup != 0 {
		t.Fatal("unrelated pins on a Direct route")
	}
	legacy := sync("primary", "legacy", "")
	raw, err := json.Marshal(legacy)
	if err != nil || strings.Contains(string(raw), "tls_peers") || strings.Contains(string(raw), "tls_from_group") || strings.Contains(string(raw), "reverse_pins") {
		t.Fatal("legacy node received trust metadata", err)
	}
}

func TestTLSReverseAddressBinding(t *testing.T) {
	u := sampleDB(t)
	a, b, outPin := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	pinFixture(t,
		&DeviceGroup{ID: 2, Type: GroupOut, Token: "out", TunnelProto: "ws"},
		&DeviceGroup{ID: 3, Type: GroupIn, Token: "unrelated", Config: `{"reverse_group":[2]}`},
		&Node{ID: 103, GroupID: 3, UID: "not-in-path", TLSSPKI: strings.Repeat("d", 64), RevPort: 3012, Advertise: "other.test", LastSeen: time.Now()},
		&Rule{ID: 1, UserID: u.ID, InGroupID: 1, OutGroupID: 2, ListenPort: 3010, Targets: "target.test:443"})
	entry := syncReq{UID: "entry", Advertise: "in.test", RevPort: 3011, TLSSPKI: a, LocalGroup: json.RawMessage(`{"reverse_group":[2]}`)}
	src := syncNodeForTest(t, "fixture", entry, 200)
	if len(src.Rules) != 1 || !src.Rules[0].Out.Reverse {
		t.Fatal("reverse override not used")
	}
	sync := func() syncResp {
		t.Helper()
		return syncNodeForTest(t, "out", syncReq{UID: "egress", TLSSPKI: outPin}, 200)
	}
	resp := sync()
	if !slices.Equal(resp.Reverse, []string{"in.test:3011"}) || !maps.Equal(resp.ReversePins, map[string]string{"in.test:3011": a}) || resp.Rules[0].TLSFromGroup != 1 {
		t.Fatal("reverse address lacks an exact binding")
	}
	src = syncNodeForTest(t, "fixture", entry, 200)
	if len(src.TLSPeers[2]) != 1 {
		t.Fatal("missing reverse TLS peers")
	}
	clash := entry
	clash.UID, clash.TLSSPKI = "second", b
	syncNodeForTest(t, "fixture", clash, 200)
	if r := sync(); len(r.Reverse) != 0 || len(r.ReversePins) != 0 {
		t.Fatal("ambiguous address must not be used")
	}
	clash.RevPort, clash.TLSSPKI = 3030, ""
	syncNodeForTest(t, "fixture", clash, 200)
	if r := sync(); len(r.Reverse) != 1 || !maps.Equal(r.ReversePins, map[string]string{"in.test:3011": a}) {
		t.Fatal("unpinned address was not excluded")
	}
	entry.TLSSPKI = b
	syncNodeForTest(t, "fixture", entry, 200)
	if r := sync(); r.ReversePins["in.test:3011"] != b {
		t.Fatal("reverse pin rotation failed")
	}
	if err := db.Model(&Rule{}).Where("id = ?", 1).Update("paused", true).Error; err != nil {
		t.Fatal(err)
	}
	if r := sync(); len(r.TLSPeers)+len(r.Reverse)+len(r.ReversePins) != 0 {
		t.Fatal("paused rule still exposes a reverse route")
	}
}

func TestTLSCredentialReset(t *testing.T) {
	u := sampleDB(t)
	u.AllowDevice = true
	pinFixture(t, &DeviceGroup{ID: 2, Type: GroupOut, OwnerID: u.ID, Token: "personal"})
	req := syncReq{UID: "peer", TLSSPKI: strings.Repeat("a", 64)}
	syncNodeForTest(t, "fixture", req, 200)
	req.TLSSPKI = strings.Repeat("b", 64)
	syncNodeForTest(t, "personal", req, 200)
	for _, tc := range []struct {
		id, old string
		h       gin.HandlerFunc
	}{{"1", "fixture", handleAdminResetGroupToken}, {"2", "personal", handlePersonalToken}} {
		w := request(t, u, func(c *gin.Context) {
			c.Params = gin.Params{{Key: "id", Value: tc.id}}
			tc.h(c)
		}, "POST", "{}")
		if w.Code != 200 {
			t.Fatal("credential reset failed", w.Code)
		}
		syncNodeForTest(t, tc.old, req, 401)
		var peer Node
		if err := db.Where("group_id = ?", tc.id).First(&peer).Error; err != nil || peer.TLSSPKI != "" {
			t.Fatal("prior registration survived reset", err)
		}
		if tc.id == "1" {
			var other Node
			if err := db.Where("group_id = ?", 2).First(&other).Error; err != nil || other.TLSSPKI != req.TLSSPKI {
				t.Fatal("unrelated registration affected", err)
			}
		}
	}
}
