package generator

import "testing"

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
