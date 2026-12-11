package registry

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"
)

// ICEConfig can supply coturn REST credentials for TURN URLs. STUN servers
// are kept available for direct connectivity in either credential mode.
type ICEConfig struct {
	Servers      []ICEServer
	SharedSecret string
	Lifetime     time.Duration
}

func turnURL(url string) bool {
	return strings.HasPrefix(url, "turn:") || strings.HasPrefix(url, "turns:")
}

func containsTURN(server ICEServer) bool {
	for _, url := range server.URLs {
		if turnURL(url) {
			return true
		}
	}
	return false
}

func (config ICEConfig) forIdentity(identity Credential, now time.Time) []ICEServer {
	if config.SharedSecret == "" {
		return config.Servers
	}
	ttl := config.Lifetime
	if ttl == 0 {
		ttl = 24 * time.Hour
	}
	username := strconv.FormatInt(now.Add(ttl).Unix(), 10) + ":" + identity.ID
	mac := hmac.New(sha1.New, []byte(config.SharedSecret))
	// coturn's time-limited credential format uses HMAC-SHA1.
	mac.Write([]byte(username))
	password := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	result := append([]ICEServer(nil), config.Servers...)
	for i, server := range result {
		if containsTURN(server) {
			result[i].Username, result[i].Credential = username, password
		}
	}
	return result
}

func (config ICEConfig) Check() error {
	if config.Lifetime < 0 || config.SharedSecret == "" && config.Lifetime != 0 {
		return errors.New("invalid TURN credential lifetime")
	}
	if config.SharedSecret != "" {
		found := false
		for _, server := range config.Servers {
			if containsTURN(server) {
				if server.Username != "" || server.Credential != "" {
					return errors.New("shared-secret TURN servers must omit static credentials")
				}
				found = true
			}
		}
		if !found {
			return errors.New("TURN shared secret requires a TURN server URL")
		}
	}
	return CheckICEConfig(Config{ICEServers: config.forIdentity(Credential{ID: "test"}, time.Now())})
}
