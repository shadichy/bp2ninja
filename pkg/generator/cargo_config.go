package generator

import (
	"os"
	"path/filepath"
	"strings"
)

// CargoOrigins describes where external Rust crates come from. Values are
// templates read from external config files, so no origin is hardcoded:
//
//	/etc/bp2ninja/bp2cargo.toml                                             (system)
//	$XDG_CONFIG_HOME/bp2ninja/bp2cargo.toml, ~/.config/bp2ninja/bp2cargo.toml (user, wins)
//
// Templates expand $name (crate name) and $path (Soong label path without its
// leading '/'). A gitiles-style origin may pin a branch search order after
// '#branch=':
//
//	[origins]
//	crates_io    = '$name'
//	googlesource = 'https://android.googlesource.com/platform/$path#branch=main-kernel,main,android17-release,master-kernel,master'
//	github       = 'https://github.com/$path'
type CargoOrigins struct {
	CratesIO     string
	GoogleSource string
	GitHub       string
	Git          string
	// BranchOrder is the branch search order taken from any "#branch=..." part.
	BranchOrder []string
}

// DefaultCargoOrigins applies when no config file is present.
func DefaultCargoOrigins() CargoOrigins {
	return CargoOrigins{
		CratesIO:    "$name",
		BranchOrder: []string{"main", "master"},
	}
}

// LoadCargoOrigins reads the config files in path order; later files win.
func LoadCargoOrigins() CargoOrigins {
	o := DefaultCargoOrigins()
	for _, p := range cargoConfigPaths() {
		if data, err := os.ReadFile(p); err == nil {
			parseCargoOrigins(string(data), &o)
		}
	}
	return o
}

func cargoConfigPaths() []string {
	paths := []string{"/etc/bp2ninja/bp2cargo.toml"}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		paths = append(paths, filepath.Join(xdg, "bp2ninja", "bp2cargo.toml"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".config", "bp2ninja", "bp2cargo.toml"))
	}
	return paths
}

func parseCargoOrigins(text string, o *CargoOrigins) {
	for _, line := range splitLines(text) {
		key, value, ok := splitKeyValue(line)
		if !ok {
			continue
		}
		if i := strings.Index(value, "#branch="); i >= 0 {
			if branches := splitCommaList(value[i+len("#branch="):]); len(branches) > 0 {
				o.BranchOrder = branches
			}
			value = value[:i]
		}
		switch key {
		case "crates_io", "cratesio":
			o.CratesIO = value
		case "googlesource", "gitiles":
			o.GoogleSource = value
		case "github":
			o.GitHub = value
		case "git":
			o.Git = value
		}
	}
}

// expandCargoTemplate substitutes $name and $path in an origin template.
func expandCargoTemplate(tmpl, name, path string) string {
	out := strings.ReplaceAll(tmpl, "$name", name)
	return strings.ReplaceAll(out, "$path", path)
}

func splitCommaList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := trimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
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
	eq := strings.IndexByte(line, '=')
	if eq < 0 {
		return "", "", false
	}
	key = trimSpace(line[:eq])
	value = trimSpace(line[eq+1:])
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		value = value[1 : len(value)-1]
	}
	if i := indexUnquotedHash(value); i >= 0 && !strings.HasPrefix(value[i:], "#branch=") {
		value = trimSpace(value[:i])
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
