package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/fatedier/frp/client"
	"multifrp/internal/control"
	"multifrp/internal/engine"
)

func TestComposeTunnelLifecycle(t *testing.T) {
	origin := os.Getenv("MULTIFRP_TEST_ORIGIN")
	if origin == "" {
		t.Skip("set MULTIFRP_TEST_ORIGIN to run with Compose")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	remote, err := control.NewRemote(origin, control.Enrollment{})
	if err != nil {
		t.Fatal(err)
	}
	var session *http.Cookie
	admin := func(path string, payload, result any) {
		t.Helper()
		method := http.MethodGet
		var body io.Reader
		if payload != nil {
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			method, body = http.MethodPost, bytes.NewReader(raw)
		}
		request, err := http.NewRequestWithContext(ctx, method, origin+"/api/admin/"+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if payload != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		if session != nil {
			request.AddCookie(session)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode > 299 {
			data, _ := io.ReadAll(response.Body)
			t.Fatalf("%s: %d %s", path, response.StatusCode, data)
		}
		if path == "login" {
			cookies := response.Cookies()
			if len(cookies) != 1 {
				t.Fatal("administrator session cookie missing")
			}
			session = cookies[0]
		}
		if result != nil {
			if err := json.NewDecoder(response.Body).Decode(result); err != nil {
				t.Fatal(err)
			}
		}
	}
	admin("login", map[string]string{"user": "admin", "password": os.Getenv("MULTIFRP_TEST_PASSWORD")}, nil)
	admin("domain", map[string]string{"domain": "localhost"}, nil)
	var pool struct{ PortFirst, PortLast int }
	admin("state", nil, &pool)
	if pool.PortLast-pool.PortFirst < 2 {
		t.Fatal("the lifecycle test needs at least three public ports")
	}
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
		}
	}()
	localPort := backend.Addr().(*net.TCPAddr).Port
	startClient := func(owner control.Remote, tunnel control.Tunnel) (*client.Service, func()) {
		t.Helper()
		service, err := engine.New(owner, []control.Tunnel{tunnel}, nil)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { defer close(done); _ = service.Run(ctx) }()
		stop := sync.OnceFunc(func() { service.Close(); <-done })
		t.Cleanup(stop)
		return service, stop
	}
	prepare := func(name string, port int) (control.Remote, control.Tunnel) {
		t.Helper()
		var invite struct{ Code string }
		admin("invites", struct{}{}, &invite)
		credentials, err := remote.Enroll(ctx, invite.Code, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := remote.Enroll(ctx, invite.Code, name); err == nil {
			t.Fatal("single use invite was accepted twice")
		}
		owner := remote
		owner.Credentials = credentials
		if err := owner.Submit(ctx, control.Tunnel{Name: name, LocalIP: "127.0.0.1", LocalPort: localPort}); err != nil {
			t.Fatal(err)
		}
		state, err := owner.State(ctx)
		if err != nil || len(state.Tunnels) != 1 || state.Tunnels[0].State != "pending" || state.Tunnels[0].Address != "" {
			t.Fatalf("unexpected pending state: %+v %v", state, err)
		}
		approval := map[string]any{"action": "approve"}
		if port != 0 {
			approval["port"] = port
		}
		admin("tunnels/"+state.Tunnels[0].ID, approval, nil)
		state, err = owner.State(ctx)
		if err != nil || len(state.Tunnels) != 1 || state.Tunnels[0].Address != "localhost:"+strconv.Itoa(state.Tunnels[0].Port) {
			t.Fatalf("unexpected approved state: %+v %v", state, err)
		}
		if port != 0 && state.Tunnels[0].Port != port {
			t.Fatalf("requested %d, assigned %d", port, state.Tunnels[0].Port)
		}
		return owner, state.Tunnels[0]
	}
	first, a := prepare("compose-smoke-active", pool.PortLast)
	service, stopFirst := startClient(first, a)
	second, b := prepare("compose-smoke-idle", 0)
	startClient(second, b)
	connect := func(tunnel control.Tunnel) net.Conn {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
			conn, err := net.DialTimeout("tcp", tunnel.Address, time.Second)
			if err == nil {
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				if _, err = conn.Write([]byte("hello")); err == nil {
					buffer := make([]byte, 5)
					if _, err = io.ReadFull(conn, buffer); err == nil && string(buffer) == "hello" {
						return conn
					}
				}
				conn.Close()
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("tunnel %s did not pass data", tunnel.ID)
		return nil
	}
	conn := connect(a)
	defer conn.Close()
	payload := bytes.Repeat([]byte{0x6a}, 64<<10)
	buffer := make([]byte, len(payload))
	var live, today bool
	for deadline := time.Now().Add(14 * time.Second); time.Now().Before(deadline) && (!live || !today); {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write(payload); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(conn, buffer); err != nil || !bytes.Equal(payload, buffer) {
			t.Fatalf("forward: %v", err)
		}
		var dashboard struct{ Tunnels []tunnelView }
		admin("state", nil, &dashboard)
		for _, row := range dashboard.Tunnels {
			switch row.ID {
			case a.ID:
				live = live || (row.Online && row.Rate.In > 0 && row.Rate.Out > 0)
				today = today || (row.Today.In >= uint64(len(payload)) && row.Today.Out >= uint64(len(payload)))
			case b.ID:
				if row.Rate != (rate{}) || row.Today != (traffic{}) {
					t.Fatal("idle tunnel is receiving the other tunnel's counts")
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !live || !today {
		t.Fatal("active connection did not update live rate and daily bytes")
	}
	var history struct{ Total traffic }
	admin("tunnels/"+a.ID+"/history?range=7d", nil, &history)
	if history.Total.In == 0 || history.Total.Out == 0 {
		t.Fatal("historical counts are absent")
	}
	oldAddress := a.Address
	newPort := pool.PortFirst
	if newPort == b.Port {
		newPort++
	}
	admin("tunnels/"+a.ID, map[string]any{"action": "change-port", "port": newPort}, nil)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(buffer); err == nil {
		t.Fatal("an existing connection survived moving the public entry")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("moving the public entry did not close the old connection")
	}
	if old, err := net.DialTimeout("tcp", oldAddress, time.Second); err == nil {
		old.Close()
		t.Fatal("previous public entry still accepts connections")
	}
	moved, err := first.State(ctx)
	if err != nil || len(moved.Tunnels) != 1 || moved.Tunnels[0].ID != a.ID || moved.Tunnels[0].Address != "localhost:"+strconv.Itoa(newPort) {
		t.Fatalf("client did not receive new public port: %+v %v", moved, err)
	}
	if err := engine.Update(service, moved.Tunnels, nil); err != nil {
		t.Fatal(err)
	}
	a = moved.Tunnels[0]
	conn = connect(a)
	defer conn.Close()
	admin("tunnels/"+a.ID, map[string]string{"action": "disable"}, nil)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(buffer); err == nil {
		t.Fatal("disabled tunnel connection remained open")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("disabled tunnel did not disconnect immediately")
	}
	state, err := first.State(ctx)
	if err != nil || state.Tunnels[0].Enabled {
		t.Fatalf("disabled tunnel remains enabled: %v", err)
	}
	admin("tunnels/"+a.ID, map[string]string{"action": "enable"}, nil)
	reconnected := connect(a)
	reconnected.Close()
	stopFirst()
	startClient(first, a)
	reconnected = connect(a)
	reconnected.Close()
	admin("tunnels/"+a.ID, map[string]string{"action": "disable"}, nil)
	other := connect(b)
	defer other.Close()
	admin("devices/"+second.Credentials.DeviceID+"/revoke", struct{}{}, nil)
	var revoked control.RemoteError
	if _, err := second.State(ctx); !errors.As(err, &revoked) || revoked.Code != 403 {
		t.Fatalf("revoked credential still usable: %v", err)
	}
	admin("tunnels/"+a.ID, map[string]string{"action": "delete"}, nil)
	state, err = first.State(ctx)
	if err != nil || len(state.Tunnels) != 0 {
		t.Fatalf("deleted tunnel still visible to device: %+v %v", state, err)
	}
	admin("devices/"+second.Credentials.DeviceID+"/delete", struct{}{}, nil)
	var dashboard struct {
		Devices []device
		Tunnels []tunnelView
	}
	admin("state", nil, &dashboard)
	for _, item := range dashboard.Devices {
		if item.ID == second.Credentials.DeviceID {
			t.Fatal("deleted device still listed")
		}
	}
	for _, tunnel := range dashboard.Tunnels {
		if tunnel.ID == a.ID || tunnel.ID == b.ID {
			t.Fatal("deleted tunnel still listed")
		}
	}
	replacement, reused := prepare("compose-smoke-reuse", b.Port)
	admin("tunnels/"+reused.ID, map[string]any{"action": "change-port", "port": a.Port}, nil)
	replacementPath := "devices/" + replacement.Credentials.DeviceID
	admin(replacementPath+"/revoke", struct{}{}, nil)
	admin(replacementPath+"/delete", struct{}{}, nil)
}
