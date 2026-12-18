package swarm

import (
	"errors"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type AutoAttachRule struct {
	MatchRemote string   `yaml:"match_remote" json:"match_remote"`
	Rooms       []string `yaml:"rooms" json:"rooms"`
	WakeKinds   []string `yaml:"wake_kinds,omitempty" json:"wake_kinds,omitempty"`
	Env         string   `yaml:"env,omitempty" json:"env,omitempty"`
}

type HubConfig struct {
	URL          string           `yaml:"url" json:"url"`
	Token        string           `yaml:"token,omitempty" json:"-"`
	TokenEnv     string           `yaml:"token_env,omitempty" json:"token_env,omitempty"`
	TokenCommand string           `yaml:"token_command,omitempty" json:"token_command,omitempty"`
	Cert         string           `yaml:"cert,omitempty" json:"cert,omitempty"`
	Key          string           `yaml:"key,omitempty" json:"key,omitempty"`
	DefaultID    string           `yaml:"default_id,omitempty" json:"default_id,omitempty"`
	AutoAttach   []AutoAttachRule `yaml:"auto_attach,omitempty" json:"auto_attach,omitempty"`
}

type ServerConfig struct {
	Listen         string            `yaml:"listen" json:"listen"`
	DB             string            `yaml:"db,omitempty" json:"db,omitempty"`
	QueenTTL       string            `yaml:"queen_ttl,omitempty" json:"queen_ttl,omitempty"`
	RoomMaxlen     int               `yaml:"room_maxlen,omitempty" json:"room_maxlen,omitempty"`
	BearerTokens   map[string]string `yaml:"bearer_tokens,omitempty" json:"-"`
	AuthVerifyURL  string            `yaml:"auth_verify_url,omitempty" json:"auth_verify_url,omitempty"`
	TrustXFCC      bool              `yaml:"trust_xfcc,omitempty" json:"trust_xfcc,omitempty"`
	AllowedDomains string            `yaml:"allowed_domains,omitempty" json:"allowed_domains,omitempty"`
	DevOwner       string            `yaml:"dev_owner,omitempty" json:"dev_owner,omitempty"`
}

type OvermindConfig struct {
	Hubs   map[string]HubConfig `yaml:"hubs,omitempty" json:"hubs,omitempty"`
	Server ServerConfig         `yaml:"server,omitempty" json:"server,omitempty"`
}

// LoadOvermindConfig reads swarm.yaml. A missing file returns an empty config without error.
func LoadOvermindConfig(path string) (OvermindConfig, error) {
	if path == "" {
		return OvermindConfig{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return OvermindConfig{}, nil
		}
		return OvermindConfig{}, err
	}
	var cfg OvermindConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return OvermindConfig{}, err
	}
	return cfg, nil
}

// ParseRoomAddr splits "@hub/room" into ("hub", "room"), "@hub" into ("hub", ""), and "room" into ("", "room").
func ParseRoomAddr(addr string) (hub, room string) {
	if !strings.HasPrefix(addr, "@") {
		return "", addr
	}
	rest := strings.TrimPrefix(addr, "@")
	if h, r, ok := strings.Cut(rest, "/"); ok {
		return h, r
	}
	return rest, ""
}

// ExpandQueenID substitutes {{room}} in a hub's default_id template.
func ExpandQueenID(tmpl, localRoom string) string {
	return strings.ReplaceAll(tmpl, "{{room}}", localRoom)
}

type AutoAttachMatch struct {
	Hub  string
	Cfg  HubConfig
	Rule AutoAttachRule
}

// MatchAutoAttach returns every hub auto_attach rule whose MatchRemote appears in remoteURL.
func (c OvermindConfig) MatchAutoAttach(remoteURL string) []AutoAttachMatch {
	if remoteURL == "" {
		return nil
	}
	norm := strings.ToLower(strings.TrimSuffix(remoteURL, ".git"))
	var out []AutoAttachMatch
	for name, hcfg := range c.Hubs {
		for _, rule := range hcfg.AutoAttach {
			if rule.MatchRemote == "" {
				continue
			}
			if strings.Contains(norm, strings.ToLower(rule.MatchRemote)) {
				out = append(out, AutoAttachMatch{Hub: name, Cfg: hcfg, Rule: rule})
			}
		}
	}
	return out
}
