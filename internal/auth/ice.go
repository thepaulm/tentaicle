package auth

import (
	"errors"
	"strings"
	"time"

	"github.com/thepaulm/tentaicle/internal/registry"
)

func (c Config) ICEConfig() (registry.ICEConfig, error) {
	config := registry.ICEConfig{Servers: c.ICEServers}
	switch c.TURNMode {
	case "", "static":
		if c.TURNSecretFile != "" || c.TURNTTL != 0 {
			return config, errors.New("TURN credential lifetime and secret file require shared-secret mode")
		}
	case "shared-secret":
		data, err := registry.ReadPrivateFile(c.TURNSecretFile)
		if err != nil {
			return config, err
		}
		config.SharedSecret = strings.TrimSpace(string(data))
		if config.SharedSecret == "" {
			return config, errors.New("empty TURN shared secret")
		}
		if c.TURNTTL < 0 || c.TURNTTL > int64((1<<63-1)/time.Second) {
			return config, errors.New("invalid TURN credential lifetime")
		}
		config.Lifetime = time.Duration(c.TURNTTL) * time.Second
	default:
		return config, errors.New("turn_mode must be static or shared-secret")
	}
	return config, config.Check()
}
