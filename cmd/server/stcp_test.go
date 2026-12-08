package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	frpconfig "github.com/fatedier/frp/pkg/config/v1"
	plugin "github.com/fatedier/frp/pkg/plugin/server"
	frpnet "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/server"
	"multifrp/internal/control"
	"multifrp/internal/engine"
)

func TestSTCPControlFlow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, data, err := openStore(path, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	g := newGateway("127.0.0.1", 30000, 30099)
	defer g.close()
	now := time.Now()
	a := &app{
		db: db, data: data, gateway: g, zone: time.UTC,
		sessions:    map[string]time.Time{"admin-sess": now.Add(time.Hour)},
		online:      map[string]bool{},
		rates:       map[string]rate{},
		stcpTotals:  map[string]traffic{},
		stcpPending: map[string]traffic{},
		runKey:      []byte("0123456789abcdef0123456789abcdef"),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/admin/state", a.admin(a.dashboard))
	mux.HandleFunc("POST /api/admin/invites", a.admin(a.invite))
	mux.HandleFunc("POST /api/admin/tunnels/{id}", a.admin(a.setTunnel))
	mux.HandleFunc("POST /api/admin/devices/{id}/revoke", a.admin(a.revoke))
	mux.HandleFunc("POST /api/client/enroll", a.enroll)
	mux.HandleFunc("GET /api/client/state", a.clientState)
	mux.HandleFunc("POST /api/client/tunnels", a.requestTunnel)
	mux.HandleFunc("POST /authorize", a.authorizeFRP)

	call := func(method, target string, body any, adminSession bool, bearer string, want int) []byte {
		t.Helper()
		var reader io.Reader
		if body != nil {
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(encoded)
		}
		req := httptest.NewRequest(method, target, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if adminSession {
			req.AddCookie(&http.Cookie{Name: "multifrp_session", Value: "admin-sess"})
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, target, rec.Code, want, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	enrollDevice := func(name string) control.Enrollment {
		t.Helper()
		raw := call(http.MethodPost, "/api/admin/invites", map[string]string{"remark": name}, true, "", 201)
		var inv invitationView
		if err := json.Unmarshal(raw, &inv); err != nil {
			t.Fatal(err)
		}
		raw = call(http.MethodPost, "/api/client/enroll", map[string]string{"code": inv.Code, "name": name}, false, "", 201)
		var cred control.Enrollment
		if err := json.Unmarshal(raw, &cred); err != nil {
			t.Fatal(err)
		}
		return cred
	}

	devA := enrollDevice("ServerPC")
	devB := enrollDevice("VisitorPC")
	devC := enrollDevice("OtherPC")

	// A 申请 STCP 隧道
	raw := call(http.MethodPost, "/api/client/tunnels", map[string]any{
		"name": "RDP", "type": "stcp", "localIP": "127.0.0.1", "localPort": 3389,
	}, false, devA.DeviceID+"."+devA.Token, 201)
	var created control.Tunnel
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	if created.Kind() != "stcp" || created.Port != 0 {
		t.Fatalf("unexpected STCP tunnel: %+v", created)
	}

	// 批准并授权给 B
	call(http.MethodPost, "/api/admin/tunnels/"+created.ID, map[string]any{
		"action": "approve", "allowedUsers": []string{devB.DeviceID},
	}, true, "", 200)

	// STCP 不允许修改公网端口，且不占用网关端口
	call(http.MethodPost, "/api/admin/tunnels/"+created.ID, map[string]any{
		"action": "change-port", "port": 30001,
	}, true, "", 400)
	if len(g.routes) != 0 || len(g.privatePorts) != 0 {
		t.Fatalf("STCP tunnel should not allocate gateway ports: routes=%d private=%d", len(g.routes), len(g.privatePorts))
	}

	// 管理后台不泄露 SecretKey
	dashRaw := call(http.MethodGet, "/api/admin/state", nil, true, "", 200)
	var dash struct {
		Tunnels []tunnelView `json:"tunnels"`
	}
	if err := json.Unmarshal(dashRaw, &dash); err != nil {
		t.Fatal(err)
	}
	if len(dash.Tunnels) != 1 || dash.Tunnels[0].SecretKey != "" || !slices.Equal(dash.Tunnels[0].AllowedUsers, []string{devB.DeviceID}) {
		t.Fatalf("unexpected dashboard tunnel: %+v", dash.Tunnels)
	}

	// A 客户端拿到 SecretKey 和 AllowedUsers
	getState := func(cred control.Enrollment) control.DeviceState {
		t.Helper()
		raw := call(http.MethodGet, "/api/client/state", nil, false, cred.DeviceID+"."+cred.Token, 200)
		var st control.DeviceState
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	stateA := getState(devA)
	if len(stateA.Tunnels) != 1 || stateA.Tunnels[0].SecretKey == "" || !slices.Equal(stateA.Tunnels[0].AllowedUsers, []string{devB.DeviceID}) {
		t.Fatalf("unexpected stateA: %+v", stateA)
	}
	secret := stateA.Tunnels[0].SecretKey

	// B 客户端拿到 VisitorGrant，C 拿不到
	stateB := getState(devB)
	if len(stateB.Visitors) != 1 || stateB.Visitors[0].SecretKey != secret || stateB.Visitors[0].ServerUser != devA.DeviceID || stateB.Visitors[0].ServerName != created.ID {
		t.Fatalf("unexpected stateB visitors: %+v", stateB.Visitors)
	}
	stateC := getState(devC)
	if len(stateC.Visitors) != 0 {
		t.Fatalf("unauthorized device C received visitors: %+v", stateC.Visitors)
	}

	// OpNewProxy 强制覆写客户端伪造的 Sk 与 AllowUsers
	authPayload := map[string]any{
		"op": plugin.OpNewProxy,
		"content": map[string]any{
			"user":        map[string]any{"user": devA.DeviceID, "metas": map[string]string{"deviceToken": devA.Token}},
			"proxy_name":  devA.DeviceID + "." + created.ID,
			"proxy_type":  "stcp",
			"sk":          "forged",
			"allow_users": []string{"*"},
		},
	}
	authRaw := call(http.MethodPost, "/authorize", authPayload, false, "", 200)
	var authResp struct {
		Reject  bool `json:"reject"`
		Content struct {
			Sk         string   `json:"sk"`
			AllowUsers []string `json:"allow_users"`
		} `json:"content"`
	}
	if err := json.Unmarshal(authRaw, &authResp); err != nil {
		t.Fatal(err)
	}
	if authResp.Reject || authResp.Content.Sk != secret || !slices.Equal(authResp.Content.AllowUsers, []string{devB.DeviceID}) {
		t.Fatalf("unexpected OpNewProxy response: %s", authRaw)
	}

	// 撤销 B 后自动从 AllowedUsers 中清理
	call(http.MethodPost, "/api/admin/devices/"+devB.DeviceID+"/revoke", map[string]any{}, true, "", 200)
	stateA = getState(devA)
	if len(stateA.Tunnels[0].AllowedUsers) != 0 {
		t.Fatalf("revoked device still in allowedUsers: %+v", stateA.Tunnels[0].AllowedUsers)
	}
}

func TestSTCPEndToEndAndAuthorization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 启动被访问的本地 echo 服务
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			conn, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port

	path := filepath.Join(t.TempDir(), "state.db")
	db, data, err := openStore(path, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	devA := control.Enrollment{DeviceID: randomID(12), Token: randomID(32)}
	devB := control.Enrollment{DeviceID: randomID(12), Token: randomID(32)}
	devC := control.Enrollment{DeviceID: randomID(12), Token: randomID(32)}
	tunnelID := randomID(12)
	secretKey := randomID(32)

	data.Devices[devA.DeviceID] = device{ID: devA.DeviceID, Name: "ServerPC", TokenHash: digest(devA.Token)}
	data.Devices[devB.DeviceID] = device{ID: devB.DeviceID, Name: "VisitorPC", TokenHash: digest(devB.Token)}
	data.Devices[devC.DeviceID] = device{ID: devC.DeviceID, Name: "DeniedPC", TokenHash: digest(devC.Token)}
	data.Tunnels[tunnelID] = control.Tunnel{
		ID:           tunnelID,
		DeviceID:     devA.DeviceID,
		Name:         "EchoSTCP",
		Type:         "stcp",
		LocalIP:      "127.0.0.1",
		LocalPort:    echoPort,
		State:        "approved",
		Enabled:      true,
		SecretKey:    secretKey,
		AllowedUsers: []string{devB.DeviceID},
	}

	g := newGateway("127.0.0.1", 30000, 30099)
	defer g.close()
	a := &app{
		db: db, data: data, gateway: g, zone: time.UTC,
		sessions:    map[string]time.Time{},
		online:      map[string]bool{},
		rates:       map[string]rate{},
		stcpTotals:  map[string]traffic{},
		stcpPending: map[string]traffic{},
		runKey:      []byte("0123456789abcdef0123456789abcdef"),
	}

	pluginLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pluginLn.Close()
	pluginMux := http.NewServeMux()
	pluginMux.HandleFunc("POST /authorize", a.authorizeFRP)
	pluginSrv := &http.Server{Handler: pluginMux}
	defer pluginSrv.Close()
	go pluginSrv.Serve(pluginLn)

	frpPort := freePort(t)
	frpsCfg := &frpconfig.ServerConfig{
		BindAddr:      "127.0.0.1",
		BindPort:      frpPort,
		ProxyBindAddr: "127.0.0.1",
		Transport:     frpconfig.ServerTransportConfig{TCPMux: new(true)},
		HTTPPlugins: []frpconfig.HTTPPluginOptions{{
			Name: "multifrp",
			Addr: pluginLn.Addr().String(),
			Path: "/authorize",
			Ops:  []string{plugin.OpLogin, plugin.OpNewProxy, plugin.OpPing, plugin.OpNewWorkConn},
		}},
	}
	if err := frpsCfg.Complete(); err != nil {
		t.Fatal(err)
	}
	frps, err := server.NewService(frpsCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer frps.Close()
	go frps.Run(ctx)

	// WebSocket 反向代理入口
	frpProxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(frpPort))})
	wsMux := http.NewServeMux()
	wsMux.HandleFunc("GET "+frpnet.FrpWebsocketPath, func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		frpProxy.ServeHTTP(w, r)
	})
	wsSrv := httptest.NewServer(wsMux)
	defer wsSrv.Close()

	// 启动设备 A（STCP 暴露端）
	remoteA, err := control.NewRemote(wsSrv.URL, devA)
	if err != nil {
		t.Fatal(err)
	}
	svcA, err := engine.New(remoteA, []control.Tunnel{data.Tunnels[tunnelID]}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer svcA.Close()
	go svcA.Run(ctx)

	// 启动设备 B（已授权 STCP 访问端）
	visitorPortB := freePort(t)
	remoteB, err := control.NewRemote(wsSrv.URL, devB)
	if err != nil {
		t.Fatal(err)
	}
	svcB, err := engine.New(remoteB, nil, []engine.VisitorSpec{{
		TunnelID:   tunnelID,
		ServerUser: devA.DeviceID,
		ServerName: tunnelID,
		SecretKey:  secretKey,
		BindAddr:   "127.0.0.1",
		BindPort:   visitorPortB,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer svcB.Close()
	go svcB.Run(ctx)

	// 等待端到端 STCP 通道可用并验证 TCP 往返
	deadline := time.Now().Add(10 * time.Second)
	var roundTripErr error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(visitorPortB)), time.Second)
		if err != nil {
			roundTripErr = err
			time.Sleep(150 * time.Millisecond)
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write([]byte("hello-stcp")); err != nil {
			conn.Close()
			roundTripErr = err
			time.Sleep(150 * time.Millisecond)
			continue
		}
		buf := make([]byte, len("hello-stcp"))
		if _, err := io.ReadFull(conn, buf); err != nil {
			conn.Close()
			roundTripErr = err
			time.Sleep(150 * time.Millisecond)
			continue
		}
		conn.Close()
		if string(buf) == "hello-stcp" {
			roundTripErr = nil
			break
		}
		roundTripErr = io.ErrUnexpectedEOF
	}
	if roundTripErr != nil {
		t.Fatalf("authorized STCP visitor round-trip failed: %v", roundTripErr)
	}

	// 启动未授权设备 C（即使持有相同 SecretKey 也应被拒绝）
	visitorPortC := freePort(t)
	remoteC, err := control.NewRemote(wsSrv.URL, devC)
	if err != nil {
		t.Fatal(err)
	}
	svcC, err := engine.New(remoteC, nil, []engine.VisitorSpec{{
		TunnelID:   tunnelID,
		ServerUser: devA.DeviceID,
		ServerName: tunnelID,
		SecretKey:  secretKey,
		BindAddr:   "127.0.0.1",
		BindPort:   visitorPortC,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer svcC.Close()
	go svcC.Run(ctx)

	time.Sleep(400 * time.Millisecond)
	connC, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(visitorPortC)), time.Second)
	if err == nil {
		_ = connC.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = connC.Write([]byte("should-fail"))
		buf := make([]byte, len("should-fail"))
		if _, readErr := io.ReadFull(connC, buf); readErr == nil {
			connC.Close()
			t.Fatal("unauthorized device C unexpectedly succeeded in accessing STCP tunnel")
		}
		connC.Close()
	}
}
