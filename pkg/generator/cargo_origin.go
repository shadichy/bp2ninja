package generator

import (
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

// gitilesRepo caches, per candidate path, the repository that owns it and the
// branch the lookup pinned. Walking up the path and remembering each answer is
// what keeps the gitiles probing cheap.
type gitilesRepo struct {
	repo      string
	branch    string
	remainder string
}

var (
	gitilesCacheMu sync.Mutex
	gitilesCache   = map[string]*gitilesRepo{}
)

// splitSoongRustLabel turns "//external/rust/.../crates/icu_properties:libicu_properties"
// into path "external/rust/.../crates/icu_properties" and crate "icu_properties".
// Without a ':' divider the crate is the last path element.
func splitSoongRustLabel(label string) (path, name string) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(label, "//"), "/")
	if i := strings.LastIndex(trimmed, ":"); i >= 0 {
		path = trimmed[:i]
		name = trimmed[i+1:]
	} else {
		path = trimmed
		if j := strings.LastIndex(path, "/"); j >= 0 {
			name = path[j+1:]
		} else {
			name = path
		}
	}
	name = strings.TrimPrefix(name, "lib")
	name = strings.ReplaceAll(name, "-", "_")
	return path, sanitiseCargoKey(name)
}

// resolveGitilesOrigin walks path upwards until it finds a git repository on the
// server, trying each configured branch in order. Gitiles hosts repositories at
// directory granularity, so ".../android-crates-io/crates/icu_properties" is not
// a repository while ".../android-crates-io" is.
func resolveGitilesOrigin(origins CargoOrigins, path string) (*gitilesRepo, error) {
	if origins.GoogleSource == "" {
		return nil, fmt.Errorf("no googlesource origin configured")
	}

	segments := strings.Split(path, "/")
	for depth := len(segments); depth > 0; depth-- {
		candidate := strings.Join(segments[:depth], "/")
		key := origins.GoogleSource + "|" + candidate

		gitilesCacheMu.Lock()
		cached, ok := gitilesCache[key]
		gitilesCacheMu.Unlock()
		if ok {
			if cached == nil {
				continue
			}
			rest := strings.TrimPrefix(path, candidate)
			return &gitilesRepo{repo: cached.repo, branch: cached.branch, remainder: rest}, nil
		}

		url := expandCargoTemplate(origins.GoogleSource, "", candidate)
		for _, branch := range origins.BranchOrder {
			if gitRemoteHasBranch(url, branch) {
				found := &gitilesRepo{repo: url, branch: branch}
				gitilesCacheMu.Lock()
				gitilesCache[key] = found
				gitilesCacheMu.Unlock()
				rest := strings.TrimPrefix(path, candidate)
				return &gitilesRepo{repo: url, branch: branch, remainder: rest}, nil
			}
		}

		gitilesCacheMu.Lock()
		gitilesCache[key] = nil
		gitilesCacheMu.Unlock()
	}
	return nil, fmt.Errorf("no git repository found for %q under %s", path, origins.GoogleSource)
}

func gitRemoteHasBranch(url, branch string) bool {
	cmd := exec.Command("git", "ls-remote", "--heads", url, branch)
	out, err := cmd.Output()
	return err == nil && strings.Contains(string(out), "refs/heads/"+branch)
}
