package engine

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/fatedier/frp/client"
	"github.com/fatedier/frp/pkg/config/source"
	v1 "github.com/fatedier/frp/pkg/config/v1"
	"multifrp/internal/control"
)

// VisitorSpec describes a locally bound STCP visitor to run inside frpc.
type VisitorSpec struct {
	TunnelID   string
	ServerUser string
	ServerName string
	SecretKey  string
	BindAddr   string
	BindPort   int
}

func New(remote control.Remote, tunnels []control.Tunnel, visitors []VisitorSpec) (*client.Service, error) {
	port := 443
	protocol := "wss"
	if remote.Origin.Scheme == "http" {
		port, protocol = 80, "websocket"
	}
	if raw := remote.Origin.Port(); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 65535 {
			return nil, fmt.Errorf("服务器端口无效")
		}
		port = value
	}
	config := &v1.ClientCommonConfig{
		ServerAddr: remote.Origin.Hostname(), ServerPort: port, User: remote.Credentials.DeviceID, ClientID: remote.Credentials.DeviceID,
		LoginFailExit: new(false), Metadatas: map[string]string{"deviceToken": remote.Credentials.Token},
		Transport: v1.ClientTransportConfig{Protocol: protocol, WireProtocol: "v2", TCPMux: new(true), HeartbeatInterval: 10, HeartbeatTimeout: 30,
			TLS: v1.TLSClientConfig{Enable: new(protocol == "wss"), TLSConfig: v1.TLSConfig{UseSystemCa: true}}},
	}
	if err := config.Complete(); err != nil {
		return nil, err
	}
	src := source.NewConfigSource()
	if err := src.ReplaceAll(proxies(tunnels), visitorConfigs(visitors)); err != nil {
		return nil, err
	}
	return client.NewService(client.ServiceOptions{Common: config, ConfigSourceAggregator: source.NewAggregator(src)})
}

func Update(service *client.Service, tunnels []control.Tunnel, visitors []VisitorSpec) error {
	return service.UpdateAllConfigurer(proxies(tunnels), visitorConfigs(visitors))
}

func proxies(tunnels []control.Tunnel) []v1.ProxyConfigurer {
	result := make([]v1.ProxyConfigurer, 0, len(tunnels))
	for _, t := range tunnels {
		if t.State != "approved" || !t.Enabled {
			continue
		}
		if t.Kind() == "stcp" {
			if t.SecretKey == "" {
				continue
			}
			proxy := &v1.STCPProxyConfig{
				ProxyBaseConfig: v1.ProxyBaseConfig{
					Name: t.ID, Type: "stcp", ProxyBackend: v1.ProxyBackend{LocalIP: t.LocalIP, LocalPort: t.LocalPort},
				},
				Secretkey:  t.SecretKey,
				AllowUsers: slices.Clone(t.AllowedUsers),
			}
			proxy.Complete()
			result = append(result, proxy)
			continue
		}
		proxy := &v1.TCPProxyConfig{ProxyBaseConfig: v1.ProxyBaseConfig{
			Name: t.ID, Type: "tcp", ProxyBackend: v1.ProxyBackend{LocalIP: t.LocalIP, LocalPort: t.LocalPort},
		}, RemotePort: t.Port}
		proxy.Complete()
		result = append(result, proxy)
	}
	return result
}

func visitorConfigs(specs []VisitorSpec) []v1.VisitorConfigurer {
	result := make([]v1.VisitorConfigurer, 0, len(specs))
	for _, v := range specs {
		if v.SecretKey == "" || v.BindPort < 1 || v.BindPort > 65535 {
			continue
		}
		bindAddr := v.BindAddr
		if bindAddr == "" {
			bindAddr = "127.0.0.1"
		}
		cfg := &v1.STCPVisitorConfig{
			VisitorBaseConfig: v1.VisitorBaseConfig{
				Name:       "stcp-" + v.TunnelID,
				Type:       "stcp",
				ServerUser: v.ServerUser,
				ServerName: v.ServerName,
				SecretKey:  v.SecretKey,
				BindAddr:   bindAddr,
				BindPort:   v.BindPort,
			},
		}
		cfg.Complete()
		result = append(result, cfg)
	}
	return result
}
