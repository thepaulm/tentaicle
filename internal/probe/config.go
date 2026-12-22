package probe

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

type userConfig struct {
	Registry     string `json:"registry"`
	InhibitSleep bool   `json:"inhibit_sleep"`
	RelayOnly    bool   `json:"relay_only"`
	LogLevel     string `json:"log_level"`
}

func readUserConfig() (userConfig, error) {
	var config userConfig
	dir, err := os.UserConfigDir()
	if err != nil {
		return config, nil
	}
	data, err := os.ReadFile(filepath.Join(dir, "tentaicle", "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return config, err
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return config, fmt.Errorf("read Tentaicle user config: %w", err)
	}
	return config, nil
}

func configBool(flags *flag.FlagSet, name, env string, fallback bool) (bool, error) {
	if flagVisits(flags)[name] {
		return strconv.ParseBool(flags.Lookup(name).Value.String())
	}
	if value, ok := os.LookupEnv(env); ok {
		set, err := strconv.ParseBool(value)
		if err != nil {
			return false, fmt.Errorf("%s must be true or false", env)
		}
		return set, nil
	}
	return fallback, nil
}

func flagVisits(flags *flag.FlagSet) map[string]bool {
	set := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}
