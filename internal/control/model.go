package control

// Tunnel is the configuration shared by the server and Windows client.
type Tunnel struct {
	ID           string   `json:"id"`
	DeviceID     string   `json:"deviceID"`
	Name         string   `json:"name"`
	Type         string   `json:"type,omitempty"`
	LocalIP      string   `json:"localIP"`
	LocalPort    int      `json:"localPort"`
	Port         int      `json:"port"`
	State        string   `json:"state"`
	Enabled      bool     `json:"enabled"`
	Online       bool     `json:"online"`
	Address      string   `json:"address"`
	SecretKey    string   `json:"secretKey,omitempty"`
	AllowedUsers []string `json:"allowedUsers,omitempty"`
}

func (t Tunnel) Kind() string {
	if t.Type == "stcp" {
		return "stcp"
	}
	return "tcp"
}

// VisitorGrant describes an STCP tunnel this device is authorized to access.
type VisitorGrant struct {
	TunnelID     string `json:"tunnelID"`
	Name         string `json:"name"`
	ServerDevice string `json:"serverDevice"`
	ServerUser   string `json:"serverUser"`
	ServerName   string `json:"serverName"`
	SecretKey    string `json:"secretKey"`
	Online       bool   `json:"online"`
}

type DeviceState struct {
	DeviceID string         `json:"deviceID"`
	Tunnels  []Tunnel       `json:"tunnels"`
	Visitors []VisitorGrant `json:"visitors,omitempty"`
}

type Enrollment struct {
	DeviceID string `json:"deviceID"`
	Token    string `json:"token"`
}
