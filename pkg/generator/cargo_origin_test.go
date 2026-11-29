package generator

import "testing"

func TestSplitSoongRustLabel(t *testing.T) {
	cases := []struct{ label, wantPath, wantName string }{
		{"//external/rust/android-crates-io/crates/icu_properties:libicu_properties",
			"external/rust/android-crates-io/crates/icu_properties", "icu_properties"},
		// no ':' divider -> crate is the last path element
		{"//external/rust/foo/bar", "external/rust/foo/bar", "bar"},
	}
	for _, c := range cases {
		path, name := splitSoongRustLabel(c.label)
		if path != c.wantPath || name != c.wantName {
			t.Errorf("splitSoongRustLabel(%q) = %q, %q; want %q, %q", c.label, path, name, c.wantPath, c.wantName)
		}
	}
}

func TestCargoDependencyLineCratesIO(t *testing.T) {
	origins := CargoOrigins{CratesIO: "$name"}
	line, err := cargoDependencyLine(origins, "external/rust/x/crates/icu_casemap", "icu_casemap")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := `icu_casemap = { version = "*" }`; line != want {
		t.Errorf("got %q, want %q", line, want)
	}
}

func TestCargoDependencyLineCratesIOPinnedVersion(t *testing.T) {
	origins := CargoOrigins{CratesIO: "$name@1.2.3"}
	line, err := cargoDependencyLine(origins, "external/rust/x/crates/icu_casemap", "icu_casemap")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := `icu_casemap = { version = "1.2.3" }`; line != want {
		t.Errorf("got %q, want %q", line, want)
	}
}

func TestParseCargoOriginsBranchOrder(t *testing.T) {
	var o CargoOrigins
	parseCargoOrigins("[origins]\ngooglesource = 'https://android.googlesource.com/platform/$path#branch=main-kernel,main,android17-release,master'\n", &o)
	if got := len(o.BranchOrder); got != 4 {
		t.Fatalf("branch order = %v", o.BranchOrder)
	}
	if o.BranchOrder[0] != "main-kernel" || o.BranchOrder[3] != "master" {
		t.Errorf("unexpected branch order %v", o.BranchOrder)
	}
	if o.GoogleSource != "https://android.googlesource.com/platform/$path" {
		t.Errorf("template = %q", o.GoogleSource)
	}
}
