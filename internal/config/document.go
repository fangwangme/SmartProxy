// Package config parses the deployment TOML file and resolves the typed
// settings the service runs on.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Document is the parsed shape of one config file: table name to key
// (lower-case) to value. Values are normalized to strings so the existing
// typed readers validate TOML and legacy migration input the same way.
type Document struct {
	Sections []string
	Values   map[string]map[string]string
	// Lists keeps TOML arrays as separate elements. Values[] holds the same
	// array joined for drift display; readers that accept a list use Lists so
	// an element containing a comma is not split again.
	Lists map[string]map[string][]string
	// Order keeps the keys per section in a deterministic order, for drift
	// messages and migration output.
	Order map[string][]string
}

// ParseTOML parses a TOML config. Every setting lives in a table; a top-level
// scalar is rejected because the service has no section to apply it to.
func ParseTOML(data []byte) (*Document, error) {
	var root map[string]any
	if err := toml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	doc := &Document{
		Values: map[string]map[string]string{},
		Lists:  map[string]map[string][]string{},
		Order:  map[string][]string{},
	}
	if err := addTable(doc, "", root); err != nil {
		return nil, err
	}
	sort.Strings(doc.Sections)
	for _, section := range doc.Sections {
		sort.Strings(doc.Order[section])
	}
	return doc, nil
}

func addTable(doc *Document, section string, table map[string]any) error {
	if section != "" {
		doc.ensure(section)
	}
	var scalars, tables []string
	for key, value := range table {
		if _, ok := value.(map[string]any); ok {
			tables = append(tables, key)
			continue
		}
		scalars = append(scalars, key)
	}
	sort.Strings(scalars)
	sort.Strings(tables)
	if section == "" && len(scalars) > 0 {
		return fmt.Errorf("TOML top-level key %q is not inside a table", scalars[0])
	}
	for _, key := range scalars {
		value, list, err := tomlValue(table[key])
		if err != nil {
			return fmt.Errorf("[%s] %s: %w", section, key, err)
		}
		lower := strings.ToLower(key)
		if _, exists := doc.Values[section][lower]; exists {
			return fmt.Errorf("[%s] duplicate key %q", section, lower)
		}
		doc.Values[section][lower] = value
		if list != nil {
			if doc.Lists[section] == nil {
				doc.Lists[section] = map[string][]string{}
			}
			doc.Lists[section][lower] = list
		}
		doc.Order[section] = append(doc.Order[section], lower)
	}
	for _, key := range tables {
		child := key
		if section != "" {
			child = section + "." + key
		}
		if err := addTable(doc, child, table[key].(map[string]any)); err != nil {
			return err
		}
	}
	return nil
}

func tomlValue(value any) (string, []string, error) {
	switch typed := value.(type) {
	case string:
		return typed, nil, nil
	case int64:
		return strconv.FormatInt(typed, 10), nil, nil
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), nil, nil
	case bool:
		return strconv.FormatBool(typed), nil, nil
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			switch item.(type) {
			case map[string]any, []any:
				return "", nil, fmt.Errorf("nested arrays and inline tables are not supported")
			}
			text, _, err := tomlValue(item)
			if err != nil {
				return "", nil, err
			}
			parts = append(parts, text)
		}
		return strings.Join(parts, ", "), parts, nil
	case time.Time:
		return "", nil, fmt.Errorf("date/time values are not supported")
	default:
		return "", nil, fmt.Errorf("unsupported TOML value type %T", value)
	}
}

// LoadTOML reads one TOML config file. An INI path is refused with the
// migration instruction rather than a parser error.
func LoadTOML(path string) (*Document, error) {
	if strings.HasSuffix(strings.ToLower(path), ".ini") {
		return nil, fmt.Errorf("INI configuration is no longer supported; run `smartproxy config migrate --config %s`", path)
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		legacy := strings.TrimSuffix(path, filepath.Ext(path)) + ".ini"
		if _, statErr := os.Stat(legacy); statErr == nil {
			return nil, fmt.Errorf("legacy %s exists but TOML is the only runtime format; run `smartproxy config migrate --config %s`", legacy, legacy)
		}
	}
	if err != nil {
		return nil, err
	}
	return ParseTOML(data)
}

func (d *Document) ensure(section string) {
	if _, ok := d.Values[section]; ok {
		return
	}
	d.Sections = append(d.Sections, section)
	d.Values[section] = map[string]string{}
}

// HasSection reports whether the file declared the table.
func (d *Document) HasSection(section string) bool {
	_, ok := d.Values[section]
	return ok
}

// Get returns a value and whether the key is present.
func (d *Document) Get(section, key string) (string, bool) {
	values, ok := d.Values[section]
	if !ok {
		return "", false
	}
	value, ok := values[strings.ToLower(key)]
	return value, ok
}

// List returns a TOML array's elements. A scalar (legacy or hand-written
// comma-separated value) returns false and is left to splitList.
func (d *Document) List(section, key string) ([]string, bool) {
	values, ok := d.Lists[section]
	if !ok {
		return nil, false
	}
	list, ok := values[strings.ToLower(key)]
	if !ok {
		return nil, false
	}
	return append([]string(nil), list...), true
}

// Options returns the keys of a section in deterministic order.
func (d *Document) Options(section string) []string {
	return d.Order[section]
}
