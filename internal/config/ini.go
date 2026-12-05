// Package config parses the deployment INI file and resolves the typed
// settings the service runs on.
package config

import (
	"fmt"
	"os"
	"strings"
)

// INI is the parsed shape of one config file: section name (case-sensitive,
// like Python's ConfigParser) to key (lower-case) to value.
type INI struct {
	Sections []string
	Values   map[string]map[string]string
	// Order keeps the file's key order per section, for drift messages.
	Order map[string][]string
}

// ParseINI parses the subset of Python's INI dialect the deployments use:
// [section] headers, "key = value" and "key: value", and full-line "#" or ";"
// comments. Anything it cannot represent - continuation lines, interpolation,
// duplicate sections or keys, [DEFAULT] - fails the load instead of being
// guessed at.
func ParseINI(data []byte) (*INI, error) {
	ini := &INI{Values: map[string]map[string]string{}, Order: map[string][]string{}}
	section := ""
	lineNo := 0
	for _, raw := range strings.Split(string(data), "\n") {
		lineNo++
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed[0] == '#' || trimmed[0] == ';' {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			return nil, fmt.Errorf("line %d: continuation lines are not supported", lineNo)
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("line %d: malformed section header", lineNo)
			}
			name := strings.TrimSpace(line[1 : len(line)-1])
			if name == "" {
				return nil, fmt.Errorf("line %d: empty section name", lineNo)
			}
			if strings.EqualFold(name, "DEFAULT") {
				return nil, fmt.Errorf("line %d: [DEFAULT] is not supported", lineNo)
			}
			if _, exists := ini.Values[name]; exists {
				return nil, fmt.Errorf("line %d: duplicate section [%s]", lineNo, name)
			}
			section = name
			ini.Sections = append(ini.Sections, name)
			ini.Values[name] = map[string]string{}
			continue
		}
		if section == "" {
			return nil, fmt.Errorf("line %d: key outside a section", lineNo)
		}
		sep := strings.IndexAny(line, "=:")
		if sep < 0 {
			return nil, fmt.Errorf("line %d: expected key = value", lineNo)
		}
		key := strings.ToLower(strings.TrimSpace(line[:sep]))
		value := strings.TrimSpace(line[sep+1:])
		if key == "" {
			return nil, fmt.Errorf("line %d: empty key", lineNo)
		}
		if strings.Contains(value, "%(") {
			return nil, fmt.Errorf("line %d: interpolation is not supported", lineNo)
		}
		if _, exists := ini.Values[section][key]; exists {
			return nil, fmt.Errorf("line %d: duplicate key [%s] %s", lineNo, section, key)
		}
		ini.Values[section][key] = value
		ini.Order[section] = append(ini.Order[section], key)
	}
	return ini, nil
}

// LoadINI reads and parses one config file.
func LoadINI(path string) (*INI, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseINI(data)
}

// HasSection reports whether the file declared the section.
func (i *INI) HasSection(section string) bool {
	_, ok := i.Values[section]
	return ok
}

// Get returns a value and whether the key is present.
func (i *INI) Get(section, key string) (string, bool) {
	values, ok := i.Values[section]
	if !ok {
		return "", false
	}
	value, ok := values[strings.ToLower(key)]
	return value, ok
}

// Options returns the keys of a section in file order.
func (i *INI) Options(section string) []string {
	return i.Order[section]
}
