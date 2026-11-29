package generator

import (
	"os"
	"path/filepath"
)

// CargoOrigins holds where external Rust crates are fetched from. The values
// come from an external config file so no origin is hardcoded in the generator:
//
//	/etc/bp2ninja/bp2cargo.toml          (system)
//	~/.config/bp2ninja/bp2cargo.toml     (user, wins)
//
// Format (flat, one key per line, optional section headers):
//
//	[origins]
//	crates_io      = "*"                                     # version constraint
//	googlesource   = "https://android.googlesource.com/platform"
//	git            = "https://github.com/"
type CargoOrigins struct {
	CratesIOVersion string
	GoogleSource    string
	Git             string
}

// DefaultCargoOrigins is used when no config file is present.
func DefaultCargoOrigins() CargoOrigins {
	return CargoOrigins{
		CratesIOVersion: "*",
		GoogleSource:    "https://android.googlesource.com/platform",
		Git:             "https://github.com/",
	}
}

// LoadCargoOrigins reads the external config, falling back to the defaults for
// any key the file does not set.
func LoadCargoOrigins() CargoOrigins {
	o := DefaultCargoOrigins()
	for _, p := range cargoConfigPaths() {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		parseCargoOrigins(string(data), &o)
	}
	return o
}

func cargoConfigPaths() []string {
	paths := []string{"/etc/bp2ninja/bp2cargo.toml"}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".config", "bp2ninja", "bp2cargo.toml"))
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		paths = append(paths, filepath.Join(xdg, "bp2ninja", "bp2cargo.toml"))
	}
	return paths
}

func parseCargoOrigins(text string, o *CargoOrigins) {
	for _, line := range splitLines(text) {
		key, value, ok := splitKeyValue(line)
		if !ok {
			continue
		}
		switch key {
		case "crates_io", "cratesio":
			o.CratesIOVersion = value
		case "googlesource":
			o.GoogleSource = value
		case "git":
			o.Git = value
		}
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func splitKeyValue(line string) (key, value string, ok bool) {
	line = trimSpace(line)
	if line == "" || line[0] == '#' || line[0] == '[' {
		return "", "", false
	}
	eq := -1
	for i := 0; i < len(line); i++ {
		if line[i] == '=' {
			eq = i
			break
		}
	}
	if eq < 0 {
		return "", "", false
	}
	key = trimSpace(line[:eq])
	value = trimSpace(line[eq+1:])
	value = trimQuote(value)
	if hash := indexUnquotedHash(value); hash >= 0 {
		value = trimSpace(value[:hash])
	}
	return key, value, key != "" && value != ""
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 {
		c := s[len(s)-1]
		if c != ' ' && c != '\t' && c != '\r' {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}

func trimQuote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

func indexUnquotedHash(s string) int {
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inQuote != 0:
			if c == inQuote {
				inQuote = 0
			}
		case c == '"' || c == '\'':
			inQuote = c
		case c == '#':
			return i
		}
	}
	return -1
}
