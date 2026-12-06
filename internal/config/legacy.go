package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ParseLegacyINI parses the pre-TOML INI dialect for the one-shot migration
// command only. The running service never loads INI: a config path ending in
// .ini is refused with the migration instruction.
func ParseLegacyINI(data []byte) (*Document, error) {
	doc := &Document{Values: map[string]map[string]string{}, Order: map[string][]string{}}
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
			if _, exists := doc.Values[name]; exists {
				return nil, fmt.Errorf("line %d: duplicate section [%s]", lineNo, name)
			}
			section = name
			doc.Sections = append(doc.Sections, name)
			doc.Values[name] = map[string]string{}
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
		if _, exists := doc.Values[section][key]; exists {
			return nil, fmt.Errorf("line %d: duplicate key [%s] %s", lineNo, section, key)
		}
		doc.Values[section][key] = value
		doc.Order[section] = append(doc.Order[section], key)
	}
	return doc, nil
}

// LoadLegacyINI reads an INI file for migration.
func LoadLegacyINI(path string) (*Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseLegacyINI(data)
}

// MarshalTOML writes a migrated document. Every value is quoted: the typed
// readers accept strings, and quoting preserves leading zeros and other
// values that a numeric inference would silently rewrite. Hand-written TOML
// may use native strings, integers, floats, booleans and arrays instead.
func MarshalTOML(doc *Document) []byte {
	var builder strings.Builder
	builder.WriteString("# SmartProxy configuration (TOML).\n")
	builder.WriteString("# Generated from a legacy INI file; values are quoted to preserve them exactly.\n")
	builder.WriteString("# config/config.example.toml documents every key and its default.\n\n")
	for _, section := range doc.Sections {
		builder.WriteString("[" + tomlTableName(section) + "]\n")
		for _, key := range doc.Options(section) {
			value, _ := doc.Get(section, key)
			builder.WriteString(tomlKey(key) + " = " + tomlQuote(value) + "\n")
		}
		builder.WriteString("\n")
	}
	return []byte(builder.String())
}

// MigrateINI converts one legacy INI file to TOML. It refuses to overwrite
// unless force is set, and validates the generated file with the same typed
// loader the runtime uses before it atomically replaces anything.
func MigrateINI(input, output, root string, force bool) (sections, keys int, err error) {
	if strings.EqualFold(filepath.Ext(input), ".toml") {
		return 0, 0, fmt.Errorf("%s is already TOML", input)
	}
	if filepath.Clean(input) == filepath.Clean(output) {
		return 0, 0, fmt.Errorf("input and output are the same file")
	}
	if !force {
		if _, statErr := os.Stat(output); statErr == nil {
			return 0, 0, fmt.Errorf("%s already exists; pass --force to replace it", output)
		}
	}
	doc, err := LoadLegacyINI(input)
	if err != nil {
		return 0, 0, err
	}
	data := MarshalTOML(doc)
	dir := filepath.Dir(output)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, 0, err
	}
	file, err := os.CreateTemp(dir, filepath.Base(output)+".*.tmp")
	if err != nil {
		return 0, 0, err
	}
	tempPath := file.Name()
	cleanup := func() {
		file.Close()
		os.Remove(tempPath)
	}
	if _, err := file.Write(data); err != nil {
		cleanup()
		return 0, 0, err
	}
	if err := file.Sync(); err != nil {
		cleanup()
		return 0, 0, err
	}
	if err := file.Close(); err != nil {
		os.Remove(tempPath)
		return 0, 0, err
	}
	if _, err := Load(tempPath, root); err != nil {
		os.Remove(tempPath)
		return 0, 0, fmt.Errorf("generated TOML does not load: %w", err)
	}
	if err := os.Rename(tempPath, output); err != nil {
		os.Remove(tempPath)
		return 0, 0, err
	}
	if handle, err := os.Open(dir); err == nil {
		_ = handle.Sync()
		_ = handle.Close()
	}
	for _, section := range doc.Sections {
		sections++
		keys += len(doc.Options(section))
	}
	return sections, keys, nil
}

func tomlTableName(section string) string {
	parts := strings.Split(section, ".")
	for index, part := range parts {
		if !tomlBareKey(part) {
			parts[index] = tomlQuote(part)
		}
	}
	return strings.Join(parts, ".")
}

func tomlKey(key string) string {
	if tomlBareKey(key) {
		return key
	}
	return tomlQuote(key)
}

func tomlBareKey(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '_' || char == '-' {
			continue
		}
		return false
	}
	return true
}

func tomlQuote(value string) string {
	var builder strings.Builder
	builder.WriteByte('"')
	for _, char := range value {
		switch char {
		case '"':
			builder.WriteString(`\"`)
		case '\\':
			builder.WriteString(`\\`)
		case '\n':
			builder.WriteString(`\n`)
		case '\r':
			builder.WriteString(`\r`)
		case '\t':
			builder.WriteString(`\t`)
		default:
			if char < 0x20 || char == 0x7f {
				fmt.Fprintf(&builder, `\u%04X`, char)
				continue
			}
			builder.WriteRune(char)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}
