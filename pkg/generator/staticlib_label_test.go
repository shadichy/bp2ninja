package generator

import "testing"

func TestResolveStaticLibPathSoongLabel(t *testing.T) {
	g := &Generator{moduleOutputs: map[string][]string{}}
	got := g.resolveStaticLibPath("//external/llvm-libc:llvmlibc")
	want := "libllvmlibc.a"
	if !(len(got) >= len(want) && got[len(got)-len(want):] == want) {
		t.Fatalf("label resolved to %q, want path ending in %q", got, want)
	}
	for _, c := range got {
		if c == ':' {
			t.Fatalf("resolved path %q still carries a label colon", got)
		}
	}
}
