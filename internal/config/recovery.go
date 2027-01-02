package config

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// RecoveryConfig is opt-in so existing installs need no new storage path.
type RecoveryConfig struct {
	Enabled bool   `yaml:"enabled"`
	Path    string `yaml:"path"`
	MaxSize string `yaml:"max_size"`
	Mode    string `yaml:"mode"`
}

var recoverySize = regexp.MustCompile(`^([0-9]+)\s*(B|KB|MB|GB|TB|KIB|MIB|GIB|TIB)?$`)

// ByteLimit accepts whole bytes, decimal SI or binary IEC units.
func (r RecoveryConfig) ByteLimit() (int64, error) {
	if r.MaxSize == "" {
		return 512_000_000, nil
	}
	parts := recoverySize.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(r.MaxSize)))
	if parts != nil {
		units := map[string]int64{"": 1, "B": 1, "KB": 1000, "MB": 1000000, "GB": 1000000000, "KIB": 1 << 10, "MIB": 1 << 20, "GIB": 1 << 30, "TB": 1_000_000_000_000, "TIB": 1 << 40}
		mult := units[parts[2]]
		size, err := strconv.ParseInt(parts[1], 10, 64)
		if err == nil && size <= (1<<40)/mult && size*mult >= 1_000_000 {
			return size * mult, nil
		}
	}
	return 0, fmt.Errorf("storage.recovery.max_size must be between 1MB and 1TiB, for example 512MB")
}

func (s StorageConfig) validateRecovery() error {
	r := s.Recovery
	if !r.Enabled {
		return nil
	}
	if !s.Enabled {
		return fmt.Errorf("storage.recovery requires storage.enabled")
	}
	if strings.TrimSpace(r.Path) == "" || strings.ContainsRune(r.Path, 0) || strings.Contains(r.Path, "${") {
		return fmt.Errorf("storage.recovery.path must be a dedicated directory")
	}
	switch r.Mode {
	case "", "strict", "best_effort":
	default:
		return fmt.Errorf("storage.recovery.mode must be strict or best_effort")
	}
	_, err := r.ByteLimit()
	return err
}
