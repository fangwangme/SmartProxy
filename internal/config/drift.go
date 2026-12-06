package config

import (
	"strings"
)

// Drift describes the differences between a live config and the example.
type Drift struct {
	Missing []string
	Unknown []string
	Checked bool
}

// CheckDrift compares the live file against the example. Proxy-source and
// per-source pool sections are per-deployment and are never diffed.
func (c *Config) CheckDrift(examplePath string) Drift {
	example, err := LoadTOML(examplePath)
	if err != nil {
		return Drift{}
	}
	drift := Drift{Checked: true}
	isUserDefined := func(section string) bool {
		return strings.HasPrefix(section, "proxy_source_") || strings.HasPrefix(section, "source_pool.")
	}
	for _, section := range example.Sections {
		if isUserDefined(section) {
			continue
		}
		if !c.Raw.HasSection(section) {
			drift.Missing = append(drift.Missing, "["+section+"] (entire section)")
			continue
		}
		for _, key := range example.Options(section) {
			if _, ok := c.Raw.Get(section, key); !ok {
				drift.Missing = append(drift.Missing, "["+section+"] "+key)
			}
		}
	}
	for _, section := range c.Raw.Sections {
		if isUserDefined(section) {
			continue
		}
		if !example.HasSection(section) {
			drift.Unknown = append(drift.Unknown, "["+section+"] (entire section)")
			continue
		}
		for _, key := range c.Raw.Options(section) {
			if _, ok := example.Get(section, key); !ok {
				drift.Unknown = append(drift.Unknown, "["+section+"] "+key)
			}
		}
	}
	return drift
}
