package generator

import "fmt"

// cargoDependencyLine renders one dependency entry for an external Soong Rust
// label, following the configured origin priority:
//
//  1. crates.io (the default: "$name")
//  2. github, addressed directly per path
//  3. gitiles/googlesource, walking up to the owning repository
//
// A label that names a URL wins over all of them.
func cargoDependencyLine(origins CargoOrigins, path, name string) (string, error) {
	if origins.CratesIO != "" {
		coordinate := expandCargoTemplate(origins.CratesIO, name, path)
		version := "*"
		if i := lastIndexByte(coordinate, '@'); i >= 0 {
			version = coordinate[i+1:]
			coordinate = coordinate[:i]
		}
		return fmt.Sprintf("%s = { version = %q }", name, version), nil
	}

	if origins.GitHub != "" {
		url := expandCargoTemplate(origins.GitHub, name, path)
		return fmt.Sprintf("%s = { git = %q }", name, url), nil
	}

	if origins.Git != "" {
		url := expandCargoTemplate(origins.Git, name, path)
		return fmt.Sprintf("%s = { git = %q }", name, url), nil
	}

	found, err := resolveGitilesOrigin(origins, path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s = { git = %q, branch = %q }", name, found.repo, found.branch), nil
}

func lastIndexByte(s string, b byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == b {
			return i
		}
	}
	return -1
}
