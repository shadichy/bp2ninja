package generator

import (
	"os"
	"path/filepath"
	"testing"
)

// API 37 declares libicu4x_bionic as a rust_library_rlib, so the graph produces
// libicu4x_bionic.rlib while libc still lists it in whole_static_libs. An rlib is
// an ar archive and can be handed to ADDLIB, so it must be accepted where a .a is.
func TestPickArchiveOutputPrefersAThenRlib(t *testing.T) {
	cases := []struct {
		name string
		outs []string
		want string
	}{
		{"static library", []string{"lib/x/libfoo.so", "lib/libfoo.a"}, "lib/libfoo.a"},
		{"rust rlib only", []string{"lib/libicu4x_bionic.rlib"}, "lib/libicu4x_bionic.rlib"},
		{"both present", []string{"lib/libfoo.rlib", "lib/libfoo.a"}, "lib/libfoo.a"},
		{"neither", []string{"lib/libfoo.so"}, ""},
	}
	for _, c := range cases {
		if got := pickArchiveOutput(c.outs); got != c.want {
			t.Errorf("%s: pickArchiveOutput(%v) = %q, want %q", c.name, c.outs, got, c.want)
		}
	}
}

func TestResolveStaticLibPathAcceptsRlib(t *testing.T) {
	g := &Generator{moduleOutputs: map[string][]string{
		"libicu4x_bionic": {"lib/libicu4x_bionic.rlib"},
	}}
	if got := g.resolveStaticLibPath("libicu4x_bionic"); got != "lib/libicu4x_bionic.rlib" {
		t.Errorf("resolveStaticLibPath = %q, want the rlib", got)
	}
}

// A dependency payload passed with -prebuilt-libs carries the archive Soong would
// link (property_service's libpropertyinfoparser.a, libbase.a, ...). The MRI input
// must resolve there rather than to a path nothing creates in out/lib64.
func TestResolveStaticLibPathUsesPrebuiltLibDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lib64"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "lib64", "libpropertyinfoparser.a")
	if err := os.WriteFile(want, []byte("!<arch>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g := &Generator{opts: Options{PrebuiltLibDir: dir}}
	if got := g.resolveStaticLibPath("libpropertyinfoparser"); got != want {
		t.Errorf("resolveStaticLibPath = %q, want %q", got, want)
	}
}

// A module imported through -bp can be a cc_prebuilt_library_static whose srcs
// live in the dependency payload: the graph output is never written, so the MRI
// member has to be taken from the payload archive instead.
func TestPrebuiltArchiveResolvesImportedPrebuilt(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lib64"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "lib64", "libpropertyinfoparser.a")
	if err := os.WriteFile(want, []byte("!<arch>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g := &Generator{opts: Options{PrebuiltLibDir: dir}}
	if got := g.prebuiltArchive("libpropertyinfoparser"); got != want {
		t.Errorf("prebuiltArchive = %q, want %q", got, want)
	}
	if got := g.prebuiltArchive("libnothere"); got != "" {
		t.Errorf("prebuiltArchive(missing) = %q, want empty", got)
	}
}

// An APEX dependency payload is mounted under its package id, so the archive can
// sit one level below the mount root: <mount>/<pkgid>/lib64/libX.a.
func TestPrebuiltArchiveResolvesNestedPayload(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "x86_64.v2.com.android.property_service", "lib64")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(nested, "libpropertyinfoparser.a")
	if err := os.WriteFile(want, []byte("!<arch>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g := &Generator{opts: Options{PrebuiltLibDir: dir}}
	if got := g.prebuiltArchive("libpropertyinfoparser"); got != want {
		t.Errorf("prebuiltArchive = %q, want %q", got, want)
	}
}
