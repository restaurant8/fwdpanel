package main

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func syncNodeForTest(t *testing.T, token string, req syncReq, wantStatus int) syncResp {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, nil, func(c *gin.Context) {
		c.Request.Header.Set("Authorization", "Bearer "+token)
		handleNodeSync(c)
	}, "POST", string(body))
	if w.Code != wantStatus {
		t.Fatalf("sync %s got %d: %s", req.UID, w.Code, w.Body.String())
	}
	var resp syncResp
	if wantStatus == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
	}
	return resp
}

func TestPortReportMixedGroup(t *testing.T) {
	u := sampleDB(t)
	g := DeviceGroup{ID: 2, Type: GroupOut, Token: "out", TunnelPort: 2000, TunnelProto: "direct"}
	if err := db.Create(&g).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&Rule{UserID: u.ID, InGroupID: 1, OutGroupID: g.ID, ListenPort: 2300, Targets: "example.test:80"}).Error; err != nil {
		t.Fatal(err)
	}
	route := func() *syncOut {
		t.Helper()
		resp := syncNodeForTest(t, "fixture", syncReq{UID: "in", PortReport: true}, 200)
		if len(resp.Rules) != 1 || resp.Rules[0].Out == nil {
			t.Fatalf("missing route: %+v", resp)
		}
		return resp.Rules[0].Out
	}
	current := syncReq{UID: "new", PortReport: true, Advertise: "node.test", Weight: 4, TunnelPort: 2001}
	if r := syncNodeForTest(t, "out", current, 200); r.FixedTunnelPort || !r.EnableUDP {
		t.Fatalf("dynamic outbound: %+v", r)
	}
	legacy := syncReq{UID: "old", Advertise: "old.test", TunnelPort: 2020, WSPort: 2021}
	syncNodeForTest(t, "out", legacy, 200)
	if o := route(); len(o.Addrs) != 0 {
		t.Fatalf("not ready or unsupported Direct: %+v", o)
	}

	current.DirectPort, current.WSPort, current.TLSPort, current.UDPPort = 2010, 2011, 2012, 2013
	syncNodeForTest(t, "out", current, 200)
	if o := route(); !slices.Equal(o.Addrs, []string{"node.test:2010"}) || !slices.Equal(o.UDPAddrs, []string{"node.test:2013"}) || !slices.Equal(o.Weights, []int{4}) {
		t.Fatalf("advertised ports and weights: %+v", o)
	}
	var n Node
	if err := db.Where("uid = ?", current.UID).First(&n).Error; err != nil || n.TunnelPort != 2010 {
		t.Fatal(err, n)
	}
	if len(statusRow(&n, false).Ports) != 0 || statusRow(&n, true).Ports["direct"] != 2010 {
		t.Fatal("only admin may read ports")
	}
	for _, tc := range []struct {
		group, proto, newAddr, oldAddr string
	}{
		{"ws", "ws", "node.test:2011", "old.test:2021"},
		{"http", "http", "node.test:2011", "old.test:2021"},
		{"tls_simple", "tls", "node.test:2012", "old.test:2020"},
	} {
		if err := db.Model(&g).Update("tunnel_proto", tc.group).Error; err != nil {
			t.Fatal(err)
		}
		// 入口可能先于出口获取变更，不能沿用上一个协议的端口。
		o := route()
		if o.Proto != tc.proto || !slices.Equal(o.Addrs, []string{tc.newAddr, tc.oldAddr}) || !slices.Equal(o.Weights, []int{4, 1}) || len(o.UDPAddrs) != 0 {
			t.Fatalf("mixed group %s: %+v", tc.group, o)
		}
		syncNodeForTest(t, "out", legacy, 200)
	}
	legacy.TunnelPort = 0
	syncNodeForTest(t, "out", legacy, 200)
	current.TLSPort = 0
	syncNodeForTest(t, "out", current, 200)
	if o := route(); !slices.Equal(o.Addrs, []string{"old.test:2000"}) {
		t.Fatalf("only legacy nodes may fall back to the group port: %+v", o)
	}
	current.DirectPort = 65536
	syncNodeForTest(t, "out", current, 400)
	if err := db.First(&n, n.ID).Error; err != nil || n.DirectPort != 2010 || n.TLSPort != 0 || n.TunnelPort != 0 {
		t.Fatal(err, n)
	}
}

func TestFixedOutboundAndReversePorts(t *testing.T) {
	u := sampleDB(t)
	g := DeviceGroup{ID: 2, Type: GroupOut, Token: "out", TunnelPort: 2200, TunnelProto: "tls_simple"}
	if err := db.Create(&g).Error; err != nil {
		t.Fatal(err)
	}
	in := syncReq{UID: "in", Advertise: "reverse.test", RevPort: 2222, LocalGroup: json.RawMessage(`{"reverse_group":[2]}`)}
	syncNodeForTest(t, "fixture", in, 200)
	out := syncReq{UID: "out", Advertise: "node.test", PortReport: true}
	for _, cfg := range []string{`{"connect_type":"static","connect_address":"proxy.test","connect_port":443}`, `{"tunnel_port":2200}`} {
		w := request(t, u, func(c *gin.Context) {
			c.Params = gin.Params{{Key: "id", Value: "2"}}
			handleAdminGroupConfig(c)
		}, "PUT", cfg)
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		resp := syncNodeForTest(t, "out", out, 200)
		if !resp.FixedTunnelPort || resp.TunnelPort != 2200 || !slices.Equal(resp.Reverse, []string{"reverse.test:2222"}) {
			t.Fatalf("fixed listener or reverse peer lost: %+v", resp)
		}
		if group := loadGroup(g.ID); group.cfg().ConnectType == "static" && !slices.Equal(mustOutInfo(t, group, false).Addrs, []string{"proxy.test:443"}) {
			t.Fatal("static target must keep its external port")
		}
	}
	in.LocalGroup = nil
	syncNodeForTest(t, "fixture", in, 200)
	if r := syncNodeForTest(t, "out", out, 200); len(r.Reverse) != 0 {
		t.Fatal("stale reverse override", r.Reverse)
	}
}

func TestPortChangeNotification(t *testing.T) {
	g := DeviceGroup{Type: GroupOut, TunnelPort: 2000, TunnelProto: "ws"}
	old := Node{PortReport: true, WSPort: 2121, LastSeen: time.Now()}
	current := old
	current.TLSPort = 2222
	if nodeRouteChanged(&g, &old, &current) {
		t.Fatal("inactive protocol triggered a resync")
	}
	current.WSPort = 0
	if !nodeRouteChanged(&g, &old, &current) {
		t.Fatal("removed port did not trigger a resync")
	}
	g.Type = GroupIn
	old.RevPort, current.RevPort, current.ReverseOverride = 2222, 2222, "[3]"
	if !nodeRouteChanged(&g, &old, &current) {
		t.Fatal("reverse peer change did not trigger a resync")
	}
}
