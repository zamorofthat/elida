package config

import (
	"fmt"
	"net/url"
	"time"
)

type KVConfig struct {
	Enabled         bool          `yaml:"enabled"`
	SpillQueueDepth int           `yaml:"spill_queue_depth"`
	MetricsInterval time.Duration `yaml:"metrics_interval"`
	TTL             time.Duration `yaml:"ttl"`
	MaxEntries      int           `yaml:"prefix_index_max_entries"`
}

func (c *Config) ValidateKV() error {
	k := c.KV
	if !k.Enabled {
		return nil
	}
	if k.SpillQueueDepth < 0 || k.MaxEntries < 0 || k.TTL < 0 || k.MetricsInterval < 0 {
		return fmt.Errorf("negative KV routing limit")
	}
	groups := 0
	for name, b := range c.Backends {
		if b.KVGroup == "" {
			continue
		}
		groups++
		if b.Type != "openai" || len(b.Models) == 0 {
			return fmt.Errorf("KV backend %s requires openai format and explicit models", name)
		}
		if b.MetricsURL != "" {
			u, err := url.Parse(b.MetricsURL)
			if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
				return fmt.Errorf("invalid metrics URL for %s", name)
			}
		}
	}
	if groups == 0 {
		return fmt.Errorf("kv_routing requires backend kv_group")
	}
	return nil
}
