package generator

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"bp2ninja/pkg/eval"
	"bp2ninja/pkg/ndk"
	"bp2ninja/pkg/ninja"
	"bp2ninja/pkg/parser"
)

func TestGenerateWithSubdirectories(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.BpDir = "my_project"
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	// Parent module in root
	parentMod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libparent",
		Dir:  "",
		Properties: map[string]interface{}{
			"name":                "libparent",
			"srcs":                []interface{}{"parent.cpp"},
			"export_include_dirs": []interface{}{"include"},
		},
	}

	// Child module in tests/
	childMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "child_test",
		Dir:  "tests",
		Properties: map[string]interface{}{
			"name":        "child_test",
			"srcs":        []interface{}{"test.cpp"},
			"static_libs": []interface{}{"libparent"},
		},
	}

	modules := []*eval.EvaluatedModule{parentMod, childMod}
	if err := gen.Generate(modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	// Check parent source compilation
	if !strings.Contains(ninjaContent, "parent.cpp") {
		t.Errorf("Expected parent.cpp in ninja output")
	}

	// Check child source compilation has tests/ prefix
	if !strings.Contains(ninjaContent, "tests/test.cpp") {
		t.Errorf("Expected tests/test.cpp in ninja output")
	}

	// Check child test references libparent's exported include dir
	if !strings.Contains(ninjaContent, "-Iinclude") {
		t.Errorf("Expected -Iinclude inherited from libparent")
	}

	// Check child test links against libparent.a
	if !strings.Contains(ninjaContent, "libparent.a") {
		t.Errorf("Expected child_test to link against libparent.a")
	}
}

func TestDedupCompoundFlags(t *testing.T) {
	input := []string{
		"-fPIC",
		"-idirafter", "/path1",
		"-isystem", "/syspath",
		"-idirafter", "/path2",
		"-fPIC",
		"-idirafter", "/path1",
		"-isystem", "/syspath",
	}

	result := dedup(input)

	// Expected:
	// -fPIC
	// -idirafter /path1
	// -isystem /syspath
	// -idirafter /path2
	expected := []string{
		"-fPIC",
		"-idirafter", "/path1",
		"-isystem", "/syspath",
		"-idirafter", "/path2",
	}

	if len(result) != len(expected) {
		t.Fatalf("Expected %d items, got %d: %v", len(expected), len(result), result)
	}

	for i := range expected {
		if result[i] != expected[i] {
			t.Errorf("At index %d: expected %q, got %q (full result: %v)", i, expected[i], result[i], result)
		}
	}
}

func TestLinkImplicitsAndDualVariant(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	// Helper dependency libraries
	wholeMod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libwhole",
		Dir:  "",
		Properties: map[string]interface{}{
			"name": "libwhole",
			"srcs": []interface{}{"whole.cpp"},
		},
	}
	sharedDepMod := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "libshared_dep",
		Dir:  "",
		Properties: map[string]interface{}{
			"name": "libshared_dep",
			"srcs": []interface{}{"shared_dep.cpp"},
		},
	}

	// Dual-variant library (like libselinux)
	dualMod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libdual",
		Dir:  "",
		Properties: map[string]interface{}{
			"name": "libdual",
			"srcs": []interface{}{"dual.cpp"},
			"static": map[string]interface{}{
				"whole_static_libs": []interface{}{"libwhole"},
			},
			"shared": map[string]interface{}{
				"shared_libs": []interface{}{"libshared_dep"},
			},
		},
	}

	// Binary linking against libdual dynamically
	binMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "my_app",
		Dir:  "",
		Properties: map[string]interface{}{
			"name":        "my_app",
			"srcs":        []interface{}{"app.cpp"},
			"shared_libs": []interface{}{"libdual"},
		},
	}

	modules := []*eval.EvaluatedModule{wholeMod, sharedDepMod, dualMod, binMod}
	if err := gen.Generate(modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	// 1. libdual.so build edge should link against libshared_dep (-lshared_dep)
	if !strings.Contains(ninjaContent, "-lshared_dep") {
		t.Errorf("Expected libdual.so to link -lshared_dep")
	}

	libDir := gen.libDir()
	libdualSo := filepath.Join(libDir, "libdual.so")
	libdualA := filepath.Join(libDir, "libdual.a")
	libsharedDepSo := filepath.Join(libDir, "libshared_dep.so")
	libwholeA := filepath.Join(libDir, "libwhole.a")

	// 2. libdual.so must NOT contain --whole-archive -lwhole
	lines := strings.Split(ninjaContent, "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "build "+libdualSo+":") {
			if strings.Contains(line, "libwhole.a") {
				t.Errorf("libdual.so should not have libwhole.a as implicit: %s", line)
			}
			if !strings.Contains(line, libsharedDepSo) {
				t.Errorf("libdual.so should have %s as implicit: %s", libsharedDepSo, line)
			}
		}
		if strings.HasPrefix(line, "build "+libdualA+":") {
			if !strings.Contains(line, libwholeA) {
				t.Errorf("libdual.a should have %s as implicit: %s", libwholeA, line)
			}
			if strings.Contains(line, "libshared_dep") {
				t.Errorf("libdual.a should not have libshared_dep as implicit: %s", line)
			}
		}
		if strings.HasPrefix(line, "build out/bin/my_app:") {
			if !strings.Contains(line, libdualSo) {
				t.Errorf("my_app should have %s as implicit dependency: %s", libdualSo, line)
			}
			if strings.Contains(line, "libdual.a") {
				t.Errorf("my_app should NOT have libdual.a as implicit dependency: %s", line)
			}
		}
	}
}

func TestCppStdAndCStd(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libstd_test",
		Properties: map[string]interface{}{
			"name":    "libstd_test",
			"cpp_std": "gnu++20",
			"c_std":   "gnu11",
			"srcs":    []interface{}{"foo.cpp", "bar.c"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	if !strings.Contains(ninjaContent, "-std=gnu++20") {
		t.Errorf("Expected -std=gnu++20 in cppflags for foo.cpp, got:\n%s", ninjaContent)
	}
	if !strings.Contains(ninjaContent, "-std=gnu11") {
		t.Errorf("Expected -std=gnu11 in conlyflags for bar.c, got:\n%s", ninjaContent)
	}
}

func TestModuleRootIncludeDir(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libprocessgroup_test",
		Dir:  "system/core/libprocessgroup",
		Properties: map[string]interface{}{
			"name": "libprocessgroup_test",
			"srcs": []interface{}{"cgroup_map.cpp"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	if !strings.Contains(ninjaContent, "-Isystem/core/libprocessgroup") {
		t.Errorf("Expected -Isystem/core/libprocessgroup in includes, got:\n%s", ninjaContent)
	}
}

func TestDifferentiatedVariantSources(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	// Simulating bionic libc where static and shared define separate sources and flags
	mod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libc_test",
		Properties: map[string]interface{}{
			"name": "libc_test",
			"static": map[string]interface{}{
				"srcs":   []interface{}{"static_only.c"},
				"cflags": []interface{}{"-DLIBC_STATIC"},
			},
			"shared": map[string]interface{}{
				"srcs":   []interface{}{"shared_only.c"},
				"cflags": []interface{}{"-DLIBC_SHARED"},
			},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	// Static compile rule: out/obj/libc_test.static/static_only.o with -DLIBC_STATIC
	if !strings.Contains(ninjaContent, "out/obj/libc_test.static/static_only.o") {
		t.Errorf("Expected out/obj/libc_test.static/static_only.o in ninja output")
	}
	if !strings.Contains(ninjaContent, "-DLIBC_STATIC") {
		t.Errorf("Expected -DLIBC_STATIC in static compile flags")
	}

	// Shared compile rule: out/obj/libc_test.shared/shared_only.o with -DLIBC_SHARED
	if !strings.Contains(ninjaContent, "out/obj/libc_test.shared/shared_only.o") {
		t.Errorf("Expected out/obj/libc_test.shared/shared_only.o in ninja output")
	}
	if !strings.Contains(ninjaContent, "-DLIBC_SHARED") {
		t.Errorf("Expected -DLIBC_SHARED in shared compile flags")
	}

	libDir := gen.libDir()
	lines := strings.Split(ninjaContent, "\n")
	for _, line := range lines {
		// libc_test.a should only contain static_only.o
		if strings.HasPrefix(line, "build "+filepath.Join(libDir, "libc_test.a")+":") {
			if !strings.Contains(line, "static_only.o") {
				t.Errorf("libc_test.a should archive static_only.o: %s", line)
			}
			if strings.Contains(line, "shared_only.o") {
				t.Errorf("libc_test.a should NOT archive shared_only.o: %s", line)
			}
		}
		// libc_test.so should only contain shared_only.o
		if strings.HasPrefix(line, "build "+filepath.Join(libDir, "libc_test.so")+":") {
			if !strings.Contains(line, "shared_only.o") {
				t.Errorf("libc_test.so should link shared_only.o: %s", line)
			}
			if strings.Contains(line, "static_only.o") {
				t.Errorf("libc_test.so should NOT link static_only.o: %s", line)
			}
		}
	}
}

func TestDiscoverBpFilesWithoutRootBp(t *testing.T) {
	tempDir := t.TempDir()

	// Create subdirectories with Android.bp, but no Android.bp at root
	subA := filepath.Join(tempDir, "subA")
	subB := filepath.Join(tempDir, "subB")
	subC := filepath.Join(tempDir, "subA", "subC")
	ignoredDir := filepath.Join(tempDir, ".hidden")
	outDir := filepath.Join(tempDir, "out")

	for _, d := range []string{subA, subB, subC, ignoredDir, outDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("Failed to create dir %s: %v", d, err)
		}
		if err := os.WriteFile(filepath.Join(d, "Android.bp"), []byte("// test"), 0644); err != nil {
			t.Fatalf("Failed to write bp file in %s: %v", d, err)
		}
	}

	discovered, err := DiscoverBpFiles(tempDir)
	if err != nil {
		t.Fatalf("DiscoverBpFiles failed: %v", err)
	}

	if len(discovered) != 3 {
		t.Fatalf("Expected 3 discovered files, got %d: %+v", len(discovered), discovered)
	}

	expected := []struct {
		relDir string
		depth  int
	}{
		{"subA", 1},
		{"subB", 1},
		{"subA/subC", 2},
	}

	for i, exp := range expected {
		if discovered[i].RelDir != filepath.FromSlash(exp.relDir) {
			t.Errorf("At index %d: expected RelDir %q, got %q", i, exp.relDir, discovered[i].RelDir)
		}
		if discovered[i].Depth != exp.depth {
			t.Errorf("At index %d: expected Depth %d, got %d", i, exp.depth, discovered[i].Depth)
		}
	}
}

func TestDiscoverBpFilesExcludeDir(t *testing.T) {
	tempDir := t.TempDir()

	subA := filepath.Join(tempDir, "subA")
	subB := filepath.Join(tempDir, "subB")
	subC := filepath.Join(tempDir, "subA", "subC")

	for _, d := range []string{subA, subB, subC} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("Failed to create dir %s: %v", d, err)
		}
		if err := os.WriteFile(filepath.Join(d, "Android.bp"), []byte("// test"), 0644); err != nil {
			t.Fatalf("Failed to write bp file in %s: %v", d, err)
		}
	}

	// Exclude subA by basename — should also exclude subA/subC (it's under subA)
	discovered, _, err := DiscoverBpFilesWithCache(tempDir, false, "", []string{"subA"})
	if err != nil {
		t.Fatalf("DiscoverBpFilesWithCache failed: %v", err)
	}
	if len(discovered) != 1 {
		t.Fatalf("Expected 1 discovered file (subB only), got %d: %+v", len(discovered), discovered)
	}
	if discovered[0].RelDir != "subB" {
		t.Errorf("Expected RelDir %q, got %q", "subB", discovered[0].RelDir)
	}

	// Exclude by relative path — only exclude subA/subC, not subA itself
	discovered2, _, err := DiscoverBpFilesWithCache(tempDir, false, "", []string{"subA/subC"})
	if err != nil {
		t.Fatalf("DiscoverBpFilesWithCache failed: %v", err)
	}
	if len(discovered2) != 2 {
		t.Fatalf("Expected 2 discovered files (subA, subB), got %d: %+v", len(discovered2), discovered2)
	}
}

func TestGenerateTargetFilter(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.Targets = []string{"wanted_lib"}
	gen := New(opts, nw, nil)

	wanted := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "wanted_lib",
		Properties: map[string]interface{}{
			"srcs": []string{"wanted.c"},
		},
	}
	excluded := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "unwanted_lib",
		Properties: map[string]interface{}{
			"srcs": []string{"unwanted.c"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{wanted, excluded}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	output := buf.String()
	if !strings.Contains(output, "wanted_lib") {
		t.Error("Expected wanted_lib in output")
	}
	if strings.Contains(output, "unwanted_lib") {
		t.Error("Did not expect unwanted_lib in output")
	}
}

func TestGenerateExcludeTarget(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.ExcludeTargets = []string{"excluded_lib"}
	gen := New(opts, nw, nil)

	kept := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "kept_lib",
		Properties: map[string]interface{}{
			"srcs": []string{"kept.c"},
		},
	}
	excluded := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "excluded_lib",
		Properties: map[string]interface{}{
			"srcs": []string{"excluded.c"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{kept, excluded}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	output := buf.String()
	if !strings.Contains(output, "kept_lib") {
		t.Error("Expected kept_lib in output")
	}
	if strings.Contains(output, "excluded_lib") {
		t.Error("Did not expect excluded_lib in output")
	}
}

func TestDependencyOrderedModuleEmission(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	// Declare binary first, library second, leaf static library third
	appMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "my_app",
		Properties: map[string]interface{}{
			"name":        "my_app",
			"srcs":        []interface{}{"main.cpp"},
			"shared_libs": []interface{}{"libmid"},
		},
	}
	midMod := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "libmid",
		Properties: map[string]interface{}{
			"name":        "libmid",
			"srcs":        []interface{}{"mid.cpp"},
			"static_libs": []interface{}{"libleaf"},
		},
	}
	leafMod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libleaf",
		Properties: map[string]interface{}{
			"name": "libleaf",
			"srcs": []interface{}{"leaf.cpp"},
		},
	}

	modules := []*eval.EvaluatedModule{appMod, midMod, leafMod}
	if err := gen.Generate(modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	// Check relative positions of build edges in ninja file
	leafIdx := strings.Index(ninjaContent, "build out/lib64/libleaf.a: archive_static")
	if leafIdx == -1 {
		leafIdx = strings.Index(ninjaContent, "libleaf.a")
	}
	midIdx := strings.Index(ninjaContent, "build out/lib64/libmid.so: link_shared")
	if midIdx == -1 {
		midIdx = strings.Index(ninjaContent, "libmid.so")
	}
	appIdx := strings.Index(ninjaContent, "build out/bin/my_app: link_binary")
	if appIdx == -1 {
		appIdx = strings.Index(ninjaContent, "my_app")
	}

	if leafIdx == -1 || midIdx == -1 || appIdx == -1 {
		t.Fatalf("Missing targets in ninja content: leaf=%d, mid=%d, app=%d", leafIdx, midIdx, appIdx)
	}

	if !strings.Contains(ninjaContent, "-Wl,-soname,$soname") {
		t.Errorf("link_shared rule must pass -Wl,-soname,$soname, got:\n%s", ninjaContent)
	}
	if !strings.Contains(ninjaContent, "soname = libmid.so") {
		t.Errorf("link_shared edge must set soname to libmid.so, got:\n%s", ninjaContent)
	}

	if !(leafIdx < midIdx && midIdx < appIdx) {
		t.Errorf("Expected emission order libleaf < libmid < my_app, but got indices: leaf=%d, mid=%d, app=%d",
			leafIdx, midIdx, appIdx)
	}
}

func TestCircularDependencyFallback(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	// Mutual dependency between cycleA and cycleB; user_app depends on cycleA
	cycleA := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "cycleA",
		Properties: map[string]interface{}{
			"name":        "cycleA",
			"srcs":        []interface{}{"a.cpp"},
			"static_libs": []interface{}{"cycleB"},
		},
	}
	cycleB := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "cycleB",
		Properties: map[string]interface{}{
			"name":        "cycleB",
			"srcs":        []interface{}{"b.cpp"},
			"static_libs": []interface{}{"cycleA"},
		},
	}
	userMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "user_app",
		Properties: map[string]interface{}{
			"name":        "user_app",
			"srcs":        []interface{}{"app.cpp"},
			"static_libs": []interface{}{"cycleA"},
		},
	}

	// 1. Order [cycleA, cycleB, userMod]: should fall back to cycleA, cycleB, then user_app
	sorted1 := gen.SortModules([]*eval.EvaluatedModule{cycleA, cycleB, userMod})
	if len(gen.CircularDeps) == 0 {
		t.Errorf("Expected circular dependencies recorded in CircularDeps")
	}
	if len(sorted1) != 3 {
		t.Fatalf("Expected 3 modules, got %d", len(sorted1))
	}
	if sorted1[0].Name != "cycleA" || sorted1[1].Name != "cycleB" || sorted1[2].Name != "user_app" {
		t.Errorf("Expected fallback order [cycleA, cycleB, user_app], got [%s, %s, %s]",
			sorted1[0].Name, sorted1[1].Name, sorted1[2].Name)
	}

	// 2. Order [cycleB, cycleA, userMod]: should fall back to cycleB, cycleA, then user_app
	gen2 := New(opts, nw, nil)
	sorted2 := gen2.SortModules([]*eval.EvaluatedModule{cycleB, cycleA, userMod})
	if len(sorted2) != 3 {
		t.Fatalf("Expected 3 modules, got %d", len(sorted2))
	}
	if sorted2[0].Name != "cycleB" || sorted2[1].Name != "cycleA" || sorted2[2].Name != "user_app" {
		t.Errorf("Expected fallback order [cycleB, cycleA, user_app], got [%s, %s, %s]",
			sorted2[0].Name, sorted2[1].Name, sorted2[2].Name)
	}
}

func TestMissingDependenciesWarning(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "test_bin",
		Properties: map[string]interface{}{
			"name":        "test_bin",
			"srcs":        []interface{}{"main.cpp"},
			"shared_libs": []interface{}{"libbase", "libc", "liblog"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	expectedMissing := []string{"libbase", "libc", "liblog"}
	if len(gen.MissingDeps) != len(expectedMissing) {
		t.Fatalf("Expected %d missing deps, got %d: %v", len(expectedMissing), len(gen.MissingDeps), gen.MissingDeps)
	}
	for i, m := range expectedMissing {
		if gen.MissingDeps[i] != m {
			t.Errorf("At index %d: expected %q, got %q", i, m, gen.MissingDeps[i])
		}
	}
}

func TestCircularDependencyWithExternalPrerequisiteAndDependent(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	// cycleB is declared first, cycleA declared second, leaf declared third, user declared fourth
	// cycleB <-> cycleA mutually depend on each other.
	// cycleA also depends on leaf.
	// user depends on cycleB.
	// Requirement: leaf MUST precede cycleB and cycleA. cycleB and cycleA must follow declaration order. user must follow the cycle.
	cycleB := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "cycleB",
		Properties: map[string]interface{}{
			"name":        "cycleB",
			"srcs":        []interface{}{"b.cpp"},
			"static_libs": []interface{}{"cycleA"},
		},
	}
	cycleA := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "cycleA",
		Properties: map[string]interface{}{
			"name":        "cycleA",
			"srcs":        []interface{}{"a.cpp"},
			"static_libs": []interface{}{"cycleB", "leaf"},
		},
	}
	leaf := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "leaf",
		Properties: map[string]interface{}{
			"name": "leaf",
			"srcs": []interface{}{"leaf.cpp"},
		},
	}
	user := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "user_app",
		Properties: map[string]interface{}{
			"name":        "user_app",
			"srcs":        []interface{}{"app.cpp"},
			"static_libs": []interface{}{"cycleB"},
		},
	}

	sorted := gen.SortModules([]*eval.EvaluatedModule{cycleB, cycleA, leaf, user})
	if len(sorted) != 4 {
		t.Fatalf("Expected 4 modules, got %d", len(sorted))
	}

	names := []string{sorted[0].Name, sorted[1].Name, sorted[2].Name, sorted[3].Name}
	// leaf must be first
	if names[0] != "leaf" {
		t.Errorf("Expected 'leaf' to precede cycle, got %s (full order: %v)", names[0], names)
	}
	// cycleB before cycleA (declaration order)
	if names[1] != "cycleB" || names[2] != "cycleA" {
		t.Errorf("Expected cycle to follow declaration order [cycleB, cycleA], got [%s, %s]", names[1], names[2])
	}
	// user_app must be last
	if names[3] != "user_app" {
		t.Errorf("Expected 'user_app' to succeed cycle, got %s", names[3])
	}
}

func TestDeepCycleFourModules(t *testing.T) {
	opts := DefaultOptions(".", "out")
	gen := New(opts, ninja.NewWriter(&bytes.Buffer{}), nil)

	// Cycle: mod0 -> mod1 -> mod2 -> mod3 -> mod0
	mod0 := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "mod0",
		Properties: map[string]interface{}{
			"name":        "mod0",
			"srcs":        []interface{}{"0.cpp"},
			"static_libs": []interface{}{"mod3"},
		},
	}
	mod1 := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "mod1",
		Properties: map[string]interface{}{
			"name":        "mod1",
			"srcs":        []interface{}{"1.cpp"},
			"static_libs": []interface{}{"mod0"},
		},
	}
	mod2 := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "mod2",
		Properties: map[string]interface{}{
			"name":        "mod2",
			"srcs":        []interface{}{"2.cpp"},
			"static_libs": []interface{}{"mod1"},
		},
	}
	mod3 := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "mod3",
		Properties: map[string]interface{}{
			"name":        "mod3",
			"srcs":        []interface{}{"3.cpp"},
			"static_libs": []interface{}{"mod2"},
		},
	}

	sorted := gen.SortModules([]*eval.EvaluatedModule{mod0, mod1, mod2, mod3})
	if len(sorted) != 4 {
		t.Fatalf("Expected 4 modules, got %d", len(sorted))
	}
	for i, expected := range []string{"mod0", "mod1", "mod2", "mod3"} {
		if sorted[i].Name != expected {
			t.Errorf("At index %d: expected %s, got %s", i, expected, sorted[i].Name)
		}
	}
}

func TestFilegroupSourcePathInSubdir(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	fg := &eval.EvaluatedModule{
		Type: "filegroup",
		Name: "my_fg",
		Dir:  "sub/dir",
		Properties: map[string]interface{}{
			"name": "my_fg",
			"srcs": []interface{}{"helper.cpp"},
		},
	}

	ccMod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libconsumer",
		Dir:  "other/dir",
		Properties: map[string]interface{}{
			"name": "libconsumer",
			"srcs": []interface{}{":my_fg", "main.cpp"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{fg, ccMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	// helper.cpp should be compiled from sub/dir/helper.cpp, NEVER other/dir/sub/dir/helper.cpp
	if strings.Contains(content, "other/dir/sub/dir/helper.cpp") {
		t.Errorf("Found duplicate prepended path in ninja output: %s", content)
	}
	if !strings.Contains(content, "sub/dir/helper.cpp") {
		t.Errorf("Expected sub/dir/helper.cpp in ninja output, got: %s", content)
	}
}

func TestNestedFilegroupRecursiveResolution(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	leafFg := &eval.EvaluatedModule{
		Type: "filegroup",
		Name: "leaf_fg",
		Dir:  "sub/leaf",
		Properties: map[string]interface{}{
			"name": "leaf_fg",
			"srcs": []interface{}{"leaf.cpp"},
		},
	}

	parentFg := &eval.EvaluatedModule{
		Type: "filegroup",
		Name: "parent_fg",
		Dir:  "sub/parent",
		Properties: map[string]interface{}{
			"name": "parent_fg",
			"srcs": []interface{}{":leaf_fg", "parent.cpp"},
		},
	}

	consumerMod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libnested_consumer",
		Dir:  "root",
		Properties: map[string]interface{}{
			"name": "libnested_consumer",
			"srcs": []interface{}{":parent_fg", "main.cpp"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{leafFg, parentFg, consumerMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "sub/leaf/leaf.cpp") {
		t.Errorf("Expected sub/leaf/leaf.cpp to be resolved recursively in ninja output, got: %s", content)
	}
	if !strings.Contains(content, "sub/parent/parent.cpp") {
		t.Errorf("Expected sub/parent/parent.cpp in ninja output, got: %s", content)
	}
	if !strings.Contains(content, "root/main.cpp") {
		t.Errorf("Expected root/main.cpp in ninja output, got: %s", content)
	}
}

func TestDeferredPhonyDoesNotShadowRealTarget(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	const target = "out/lib64/libtarget.a"
	const missing = "out/lib64/libmissing.a"
	gen.emitPhonyIfNeeded(target)
	gen.emitPhonyIfNeeded(missing)
	if err := nw.Build(ninja.BuildEdge{Outputs: []string{target}, Rule: "archive_static"}); err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if err := gen.flushPendingPhonies(nw); err != nil {
		t.Fatalf("flushPendingPhonies failed: %v", err)
	}
	if err := nw.Flush(); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "build "+target+": archive_static") {
		t.Errorf("Expected real target to survive deferred phony, got:\n%s", content)
	}
	if strings.Contains(content, "build "+target+": phony") {
		t.Errorf("Expected no phony rule for shadowed target, got:\n%s", content)
	}
	if !strings.Contains(content, "build "+missing+": phony") {
		t.Errorf("Expected phony rule for unresolved target, got:\n%s", content)
	}
}

func TestCcLibraryPhonyWhenZeroObjsAndAllowMissingDeps(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	// Library with no C/C++ sources (0 C/C++ objects)
	emptyLib := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libempty_only",
		Properties: map[string]interface{}{
			"name": "libempty_only",
			"srcs": []interface{}{"notes.txt"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{emptyLib}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "build out/lib64/libempty_only.a: phony") {
		t.Errorf("Expected phony rule for out/lib64/libempty_only.a, got:\n%s", content)
	}
}

func TestEnvironmentFlagOverridesInRules(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "my_bin",
		Properties: map[string]interface{}{
			"name": "my_bin",
			"srcs": []interface{}{"main.cpp"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if strings.Contains(content, "${CFLAGS}") || strings.Contains(content, "${CCFLAGS}") {
		t.Errorf("Did not expect ${CFLAGS} or ${CCFLAGS} in cc_compile rule, got:\n%s", content)
	}
	if strings.Contains(content, "${CXXFLAGS}") || strings.Contains(content, "${CPPFLAGS}") {
		t.Errorf("Did not expect ${CXXFLAGS} or ${CPPFLAGS} in cxx_compile rule, got:\n%s", content)
	}
	if strings.Contains(content, "${ASFLAGS}") {
		t.Errorf("Did not expect ${ASFLAGS} in as_compile rule, got:\n%s", content)
	}
	if !strings.Contains(content, "command = $cc -MD -MF $out.d $cflags $includes -c $in -o $out") {
		t.Errorf("Expected cc_compile rule with $cflags before $includes without shell overrides, got:\n%s", content)
	}
	if !strings.Contains(content, "command = $cxx -MD -MF $out.d $cflags $includes -c $in -o $out") {
		t.Errorf("Expected cxx_compile rule with $cflags before $includes without shell overrides, got:\n%s", content)
	}
	if !strings.Contains(content, "command = $cc -MD -MF $out.d $asflags $includes -c $in -o $out") {
		t.Errorf("Expected as_compile rule with $asflags before $includes without shell overrides, got:\n%s", content)
	}
	if strings.Contains(content, "${LDFLAGS}") {
		t.Errorf("Did not expect ${LDFLAGS} in link rules, got:\n%s", content)
	}
}

func TestKotlinPureCompilation(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "android_library",
		Name: "android_onboarding.common",
		Properties: map[string]interface{}{
			"name": "android_onboarding.common",
			"srcs": []interface{}{"Common.kt", "Utils.kt"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "build out/lib64/android_onboarding.common.jar: kotlinc_compile") {
		t.Errorf("Expected kotlinc_compile rule for pure-Kotlin module, got:\n%s", content)
	}
	if !strings.Contains(content, "$kotlinc -d out/classes/android_onboarding.common") {
		t.Errorf("Expected $kotlinc in command, got:\n%s", content)
	}
	if strings.Contains(content, "$javac") {
		t.Errorf("Did not expect $javac in pure-Kotlin module command, got:\n%s", content)
	}
}

func TestKotlinJavaMixedCompilation(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "mixed_lib",
		Properties: map[string]interface{}{
			"name":        "mixed_lib",
			"srcs":        []interface{}{"Foo.kt", "Bar.java"},
			"static_libs": []interface{}{"dep_lib"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "build out/lib64/mixed_lib.jar: kotlin_java_compile") {
		t.Errorf("Expected kotlin_java_compile rule for mixed module, got:\n%s", content)
	}
	if !strings.Contains(content, "$kotlinc") || !strings.Contains(content, "$javac") {
		t.Errorf("Expected both $kotlinc and $javac in mixed compilation command, got:\n%s", content)
	}
	if !strings.Contains(content, "out/lib64/dep_lib.jar") {
		t.Errorf("Expected dep_lib.jar in classpath/implicits, got:\n%s", content)
	}
}

func TestKotlinMultiplatformCompilation(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "multiplatform_lib",
		Properties: map[string]interface{}{
			"name":         "multiplatform_lib",
			"srcs":         []interface{}{"Platform.kt"},
			"common_srcs":  []interface{}{"Common.kt"},
			"kotlincflags": []interface{}{"-Xjvm-default=all", "-opt-in=kotlin.ExperimentalStdlibApi"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "-Xmulti-platform") {
		t.Errorf("Expected -Xmulti-platform in kotlinc flags, got:\n%s", content)
	}
	if !strings.Contains(content, "-Xcommon-sources=Common.kt") {
		t.Errorf("Expected -Xcommon-sources in kotlinc flags, got:\n%s", content)
	}
	if !strings.Contains(content, "-Xjvm-default=all") {
		t.Errorf("Expected -Xjvm-default=all in kotlinc flags, got:\n%s", content)
	}
}

func TestJavaAconfigLibraryCompilation(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	declMod := &eval.EvaluatedModule{
		Type: "aconfig_declarations",
		Name: "test.flags-aconfig",
		Properties: map[string]interface{}{
			"name":    "test.flags-aconfig",
			"package": "com.test.flags",
			"srcs":    []interface{}{"flags.aconfig"},
		},
	}

	libMod := &eval.EvaluatedModule{
		Type: "java_aconfig_library",
		Name: "test_flags_lib",
		Properties: map[string]interface{}{
			"name":                 "test_flags_lib",
			"aconfig_declarations": "test.flags-aconfig",
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{declMod, libMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "build out/gen/test_flags_lib/test_flags_lib.srcjar: aconfig_java") {
		t.Errorf("Expected aconfig_java rule for srcjar, got:\n%s", content)
	}
	if !strings.Contains(content, "build out/lib64/test_flags_lib.jar: aconfig_compile_java out/gen/test_flags_lib/test_flags_lib.srcjar") {
		t.Errorf("Expected aconfig_compile_java rule for jar, got:\n%s", content)
	}
	if !strings.Contains(content, "out/lib64/aconfig-annotations-lib.jar") {
		t.Errorf("Expected aconfig-annotations-lib.jar in classpath/implicits, got:\n%s", content)
	}
}

func TestJavaPureCompilationWithClasspath(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "pure_java",
		Properties: map[string]interface{}{
			"name": "pure_java",
			"srcs": []interface{}{"Hello.java"},
			"libs": []interface{}{"some_api"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "build out/lib64/pure_java.jar: javac_compile") {
		t.Errorf("Expected javac_compile rule for pure Java module, got:\n%s", content)
	}
	if strings.Contains(content, "$kotlinc") {
		t.Errorf("Did not expect $kotlinc in pure Java module command, got:\n%s", content)
	}
	if !strings.Contains(content, "out/lib64/some_api.jar") {
		t.Errorf("Expected some_api.jar in classpath/implicits, got:\n%s", content)
	}
	if !strings.Contains(content, "$javac -encoding UTF-8 -source 17 -target 17 -Xlint:-options") {
		t.Errorf("javac invocations must pin -encoding UTF-8, got:\n%s", content)
	}
	if !strings.Contains(content, "-d out/classes/pure_java/classes") {
		t.Errorf("javac invocations must specify output dir with -d, got:\n%s", content)
	}
}

func TestJavaVersionOverride(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.JavaVersion = "8"
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "java8_lib",
		Properties: map[string]interface{}{
			"name": "java8_lib",
			"srcs": []interface{}{"src/Foo.java"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "-source 8 -target 8") {
		t.Errorf("Expected -source 8 -target 8 with opts.JavaVersion = 8, got:\n%s", content)
	}
}

func TestJavaImport(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "java_import",
		Name: "prebuilt_dagger",
		Properties: map[string]interface{}{
			"name": "prebuilt_dagger",
			"jars": []interface{}{"libs/dagger-2.40.jar"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "build out/lib64/prebuilt_dagger.jar: copy libs/dagger-2.40.jar") {
		t.Errorf("Expected copy rule for java_import, got:\n%s", content)
	}
}

func TestGensrcsSingleAndMultiFile(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "gensrcs",
		Name: "art_operator_srcs",
		Properties: map[string]interface{}{
			"name":             "art_operator_srcs",
			"cmd":              "$(location generate_operator_out) $(in) > $(out)",
			"tools":            []interface{}{"generate_operator_out"},
			"srcs":             []interface{}{"arch/instruction_set.h", "base/allocator.h"},
			"output_extension": "operator_out.cc",
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	expectedOut1 := "out/gen/art_operator_srcs/arch/instruction_set.operator_out.cc"
	expectedOut2 := "out/gen/art_operator_srcs/base/allocator.operator_out.cc"

	if !strings.Contains(content, "build "+expectedOut1+": genrule_cmd arch/instruction_set.h") {
		t.Errorf("Expected build edge for %s, got:\n%s", expectedOut1, content)
	}
	if !strings.Contains(content, "build "+expectedOut2+": genrule_cmd base/allocator.h") {
		t.Errorf("Expected build edge for %s, got:\n%s", expectedOut2, content)
	}
	if !strings.Contains(content, "generate_operator_out arch/instruction_set.h > "+expectedOut1) {
		t.Errorf("Expected expanded cmd for first source, got:\n%s", content)
	}
	if !strings.Contains(content, "generate_operator_out base/allocator.h > "+expectedOut2) {
		t.Errorf("Expected expanded cmd for second source, got:\n%s", content)
	}
}

func TestGensrcsConsumerGeneratedSources(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	genMod := &eval.EvaluatedModule{
		Type: "gensrcs",
		Name: "my_gensrcs",
		Properties: map[string]interface{}{
			"name":             "my_gensrcs",
			"cmd":              "protoc $(in) -o $(out)",
			"srcs":             []interface{}{"foo.proto"},
			"output_extension": "cc",
		},
	}

	ccMod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libconsumer",
		Properties: map[string]interface{}{
			"name":              "libconsumer",
			"srcs":              []interface{}{"main.cpp"},
			"generated_sources": []interface{}{"my_gensrcs"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{genMod, ccMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	// Generated .cc source from my_gensrcs should be compiled into an object for libconsumer
	if !strings.Contains(content, "build out/obj/libconsumer/out/gen/my_gensrcs/foo.o: cxx_compile out/gen/my_gensrcs/foo.cc") &&
		!strings.Contains(content, "foo.o: cxx_compile out/gen/my_gensrcs/foo.cc") {
		t.Errorf("Expected compiled object for generated source foo.cc, got:\n%s", content)
	}
}

func TestGensrcsConsumerGeneratedHeaders(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	genMod := &eval.EvaluatedModule{
		Type: "gensrcs",
		Name: "proto_headers",
		Properties: map[string]interface{}{
			"name":                "proto_headers",
			"cmd":                 "gen_header $(in) $(out)",
			"srcs":                []interface{}{"api.proto"},
			"output_extension":    "h",
			"export_include_dirs": []interface{}{"."},
		},
	}

	ccMod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libuser",
		Properties: map[string]interface{}{
			"name":              "libuser",
			"srcs":              []interface{}{"user.cpp"},
			"generated_headers": []interface{}{"proto_headers"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{genMod, ccMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	// Check include path
	if !strings.Contains(content, "-Iout/gen/proto_headers") {
		t.Errorf("Expected -Iout/gen/proto_headers in compiler flags, got:\n%s", content)
	}
	// Check order-only dependency on generated header
	if !strings.Contains(content, "|| out/gen/proto_headers/api.h") {
		t.Errorf("Expected order-only dependency on out/gen/proto_headers/api.h, got:\n%s", content)
	}
}

func TestExcludeSrcsGlobAndFilegroup(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	fgMod := &eval.EvaluatedModule{
		Type: "filegroup",
		Name: "my_sources",
		Properties: map[string]interface{}{
			"name": "my_sources",
			"srcs": []interface{}{
				"mojo/core/channel.cc",
				"mojo/core/channel_unittest.cc",
				"mojo/public/js/bindings.js",
			},
			"exclude_srcs": []interface{}{
				"**/*_unittest.cc",
				"mojo/public/js/**/*",
			},
		},
	}

	ccMod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libchannel",
		Properties: map[string]interface{}{
			"name": "libchannel",
			"srcs": []interface{}{
				":my_sources",
				"extra.cpp",
				"extra_test.cpp",
			},
			"exclude_srcs": []interface{}{
				"*_test.cpp",
			},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{fgMod, ccMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "mojo/core/channel.cc") {
		t.Errorf("Expected mojo/core/channel.cc in build rules")
	}
	if strings.Contains(content, "channel_unittest.cc") {
		t.Errorf("channel_unittest.cc should have been excluded by filegroup exclude_srcs")
	}
	if strings.Contains(content, "bindings.js") {
		t.Errorf("bindings.js should have been excluded by filegroup exclude_srcs")
	}
	if !strings.Contains(content, "extra.cpp") {
		t.Errorf("Expected extra.cpp in build rules")
	}
	if strings.Contains(content, "extra_test.cpp") {
		t.Errorf("extra_test.cpp should have been excluded by cc_library exclude_srcs")
	}
}

func TestProtocRuleAndIncludes(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	protoLib := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libproto_mod",
		Properties: map[string]interface{}{
			"name": "libproto_mod",
			"srcs": []interface{}{
				"protos/aconfig_storage_metadata.proto",
				"src/impl.cpp",
			},
		},
	}

	consumerBinary := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "aconfigd",
		Properties: map[string]interface{}{
			"name":        "aconfigd",
			"srcs":        []interface{}{"aconfigd.cpp"},
			"static_libs": []interface{}{"libproto_mod"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{protoLib, consumerBinary}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Verify protoc rule syntax
	// The default protoc binary name is whatever the image provides (protoc,
	// aprotoc, ...), so only the rule shape is asserted here.
	if !strings.Contains(content, "rule protoc") ||
		!strings.Contains(content, "command = mkdir -p $$(dirname $out) && $${PROTOC:-") {
		t.Errorf("Expected valid Ninja protoc rule with $$(dirname $out), got:\n%s", content)
	}

	// 2. Verify protoc edge preserving relative path
	expectedProtoOutCc := "out/gen/libproto_mod/protos/aconfig_storage_metadata.pb.cc"
	expectedProtoOutH := "out/gen/libproto_mod/protos/aconfig_storage_metadata.pb.h"
	if !strings.Contains(content, expectedProtoOutCc) || !strings.Contains(content, expectedProtoOutH) {
		t.Errorf("Expected protoc outputs for %s and %s, got:\n%s", expectedProtoOutCc, expectedProtoOutH, content)
	}

	// 3. Verify object compilation of the generated .pb.cc
	if !strings.Contains(content, "aconfig_storage_metadata.pb.o: cxx_compile "+expectedProtoOutCc) {
		t.Errorf("Expected cxx_compile for generated .pb.cc, got:\n%s", content)
	}

	// 4. Verify order-only dependency on .pb.h for local object and consumer object
	if !strings.Contains(content, "|| "+expectedProtoOutH) {
		t.Errorf("Expected order-only dependency on %s, got:\n%s", expectedProtoOutH, content)
	}

	// 5. Verify -Iout/gen/libproto_mod is passed to compiler includes
	if !strings.Contains(content, "-Iout/gen/libproto_mod") {
		t.Errorf("Expected -Iout/gen/libproto_mod in compiler includes, got:\n%s", content)
	}
}

func TestCurrentAndroidJarResolution(t *testing.T) {
	tmpDir := t.TempDir()
	p34 := filepath.Join(tmpDir, "platforms/android-34")
	p32 := filepath.Join(tmpDir, "platforms/android-32")
	if err := os.MkdirAll(p34, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p32, 0755); err != nil {
		t.Fatal(err)
	}
	jar34 := filepath.Join(p34, "android.jar")
	jar32 := filepath.Join(p32, "android.jar")
	if err := os.WriteFile(jar34, []byte("jar34"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jar32, []byte("jar32"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ANDROID_SDK", tmpDir)
	t.Setenv("ANDROID_HOME", "")

	// 1. Exact match APILevel 34
	var buf1 bytes.Buffer
	nw1 := ninja.NewWriter(&buf1)
	opts1 := DefaultOptions(".", "out")
	opts1.APILevel = 34
	gen1 := New(opts1, nw1, nil)

	resolvedJar1 := gen1.resolveCurrentAndroidJar()
	if resolvedJar1 != jar34 {
		t.Errorf("Expected resolved android.jar for API 34 to be %s, got %s", jar34, resolvedJar1)
	}

	// 2. Exact match APILevel 32
	var buf2 bytes.Buffer
	nw2 := ninja.NewWriter(&buf2)
	opts2 := DefaultOptions(".", "out")
	opts2.APILevel = 32
	gen2 := New(opts2, nw2, nil)

	resolvedJar2 := gen2.resolveCurrentAndroidJar()
	if resolvedJar2 != jar32 {
		t.Errorf("Expected resolved android.jar for API 32 to be %s, got %s", jar32, resolvedJar2)
	}

	// 3. Resolve :current_android_jar in java_library srcs
	javaMod := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "my_java_lib",
		Properties: map[string]interface{}{
			"name": "my_java_lib",
			"srcs": []interface{}{
				"Foo.java",
				":current_android_jar",
			},
		},
	}
	if err := gen1.Generate([]*eval.EvaluatedModule{javaMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content1 := buf1.String()
	if !strings.Contains(content1, jar34) {
		t.Errorf("Expected ninja output to contain resolved jar path %s, got:\n%s", jar34, content1)
	}

	// 4. Resolve :current_android_jar in genrule $(location :current_android_jar)
	var buf3 bytes.Buffer
	nw3 := ninja.NewWriter(&buf3)
	opts3 := DefaultOptions(".", "out")
	opts3.APILevel = 34
	gen3 := New(opts3, nw3, nil)

	genMod := &eval.EvaluatedModule{
		Type: "genrule",
		Name: "my_genrule",
		Properties: map[string]interface{}{
			"name": "my_genrule",
			"srcs": []interface{}{":current_android_jar"},
			"out":  []interface{}{"out.h"},
			"cmd":  "process $(location :current_android_jar) $(out)",
		},
	}
	if err := gen3.Generate([]*eval.EvaluatedModule{genMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content3 := buf3.String()
	if !strings.Contains(content3, "process "+jar34+" out/gen/my_genrule/out.h") {
		t.Errorf("Expected genrule cmd to expand $(location :current_android_jar) to %s, got:\n%s", jar34, content3)
	}
}

func TestGensrcsDataColonReference(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "gensrcs",
		Name: "framework-javastream-protos",
		Properties: map[string]interface{}{
			"name":             "framework-javastream-protos",
			"srcs":             []interface{}{"proto/ipconnectivity.proto"},
			"output_extension": "srcjar",
			"data":             []interface{}{":libprotobuf-internal-protos"},
			"cmd":              "protoc $(in) -o $(out)",
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	// Ninja prerequisite should NOT have leading colon
	if strings.Contains(content, ":libprotobuf-internal-protos") {
		t.Errorf("Ninja output should not contain raw colon reference :libprotobuf-internal-protos, got:\n%s", content)
	}
	// It should contain resolved reference and phony target for missing dep
	if !strings.Contains(content, "| libprotobuf-internal-protos") {
		t.Errorf("Expected implicit dependency on libprotobuf-internal-protos, got:\n%s", content)
	}
	if !strings.Contains(content, "build libprotobuf-internal-protos: phony") {
		t.Errorf("Expected phony target for libprotobuf-internal-protos, got:\n%s", content)
	}
}

func TestJavaAconfigLibraryPhony(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "java_aconfig_library",
		Name: "easter_egg_flags_lib",
		Properties: map[string]interface{}{
			"name":                 "easter_egg_flags_lib",
			"aconfig_declarations": "easter_egg_flags",
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	expectedJar := filepath.Join("out/lib64", "easter_egg_flags_lib.jar")
	if !strings.Contains(content, "build "+expectedJar+": phony") {
		t.Errorf("Expected phony target for %s, got:\n%s", expectedJar, content)
	}
}

func TestCcAconfigLibrary(t *testing.T) {
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "out")
	aconfigDir := filepath.Join(tmpDir, "services", "backup")
	if err := os.MkdirAll(aconfigDir, 0755); err != nil {
		t.Fatalf("Failed to create aconfigDir: %v", err)
	}
	aconfigContent := `
package: "com.android.server.backup"

flag {
    name: "enable_max_size_writes_to_pipes"
    namespace: "onboarding"
    description: "Enables the write buffer to pipes to be of maximum size."
    bug: "265976737"
    is_fixed_read_only: true
}
`
	if err := os.WriteFile(filepath.Join(aconfigDir, "flags.aconfig"), []byte(aconfigContent), 0644); err != nil {
		t.Fatalf("Failed to write flags.aconfig: %v", err)
	}

	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(tmpDir, outDir)
	opts.BpDir = tmpDir
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	declMod := &eval.EvaluatedModule{
		Type: "aconfig_declarations",
		Name: "backup_flags",
		Dir:  "services/backup",
		Properties: map[string]interface{}{
			"name":    "backup_flags",
			"package": "com.android.server.backup",
			"srcs":    []interface{}{"flags.aconfig"},
		},
	}

	ccAconfigMod := &eval.EvaluatedModule{
		Type: "cc_aconfig_library",
		Name: "backup_flags_cc_lib",
		Properties: map[string]interface{}{
			"name":                 "backup_flags_cc_lib",
			"aconfig_declarations": "backup_flags",
		},
	}

	ccLibMod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libandroidfw",
		Properties: map[string]interface{}{
			"name":        "libandroidfw",
			"srcs":        []interface{}{"Util.cpp"},
			"static_libs": []interface{}{"backup_flags_cc_lib"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{declMod, ccAconfigMod, ccLibMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	// 1. Verify generated header exists and has correct content
	hdrPath := filepath.Join(outDir, "gen", "backup_flags_cc_lib", "include", "com_android_server_backup.h")
	hdrBytes, err := os.ReadFile(hdrPath)
	if err != nil {
		t.Fatalf("Expected generated header at %s, got error: %v", hdrPath, err)
	}
	hdrStr := string(hdrBytes)
	if !strings.Contains(hdrStr, "namespace com::android::server::backup") {
		t.Errorf("Expected namespace com::android::server::backup in header, got:\n%s", hdrStr)
	}
	if !strings.Contains(hdrStr, "inline bool enable_max_size_writes_to_pipes()") {
		t.Errorf("Expected inline bool enable_max_size_writes_to_pipes() in header, got:\n%s", hdrStr)
	}

	// 2. Verify Ninja build file contains include directory for libandroidfw
	content := buf.String()
	expectedInc := "-I" + filepath.Join(outDir, "gen", "backup_flags_cc_lib", "include")
	if !strings.Contains(content, expectedInc) {
		t.Errorf("Expected %s in Ninja rules for libandroidfw, got:\n%s", expectedInc, content)
	}

	// 3. Verify static archive target for backup_flags_cc_lib
	expectedStatic := filepath.Join(outDir, "lib64", "libbackup_flags_cc_lib.a")
	if !strings.Contains(content, "build "+expectedStatic+": archive_static") {
		t.Errorf("Expected archive_static for %s, got:\n%s", expectedStatic, content)
	}
}

func TestTaggedModuleReferenceResolution(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	genMod := &eval.EvaluatedModule{
		Type: "genrule",
		Name: "framework-minus-apex.ravenwood-base",
		Properties: map[string]interface{}{
			"name": "framework-minus-apex.ravenwood-base",
			"out":  []interface{}{"ravenwood.jar", "ravenwood-data.txt"},
			"cmd":  "echo test > $(out)",
		},
	}

	consumerMod := &eval.EvaluatedModule{
		Type: "genrule",
		Name: "consumer",
		Properties: map[string]interface{}{
			"name": "consumer",
			"srcs": []interface{}{":framework-minus-apex.ravenwood-base{ravenwood.jar}"},
			"out":  []interface{}{"final.out"},
			"cmd":  "cat $(in) > $(out)",
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{genMod, consumerMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	expectedInput := filepath.Join("out", "gen", "framework-minus-apex.ravenwood-base", "ravenwood.jar")
	if !strings.Contains(content, expectedInput) {
		t.Errorf("Expected consumer rule to depend on %s, got:\n%s", expectedInput, content)
	}
	unexpectedInput := filepath.Join("out", "gen", "framework-minus-apex.ravenwood-base", "ravenwood-data.txt")
	if strings.Contains(content, "genrule_cmd "+expectedInput+" "+unexpectedInput) {
		t.Errorf("Consumer rule should not include non-tagged output %s", unexpectedInput)
	}
}

func TestRootTargetDefaultBounding(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	rootMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "my_main_tool",
		Dir:  "",
		Properties: map[string]interface{}{
			"name": "my_main_tool",
			"srcs": []interface{}{"main.cpp"},
		},
	}

	childMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "child_sub_tool",
		Dir:  "sub/dir",
		Properties: map[string]interface{}{
			"name": "child_sub_tool",
			"srcs": []interface{}{"child.cpp"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{rootMod, childMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	mainTarget := filepath.Join("out", "bin", "my_main_tool")
	childTarget := filepath.Join("out", "bin", "child_sub_tool")

	if !strings.Contains(content, "default "+mainTarget) {
		t.Errorf("Expected default directive to contain %s, got:\n%s", mainTarget, content)
	}
	if strings.Contains(content, "default "+mainTarget+" "+childTarget) {
		t.Errorf("Default directive should NOT contain child module target %s when root targets exist", childTarget)
	}
}

func TestCcBinaryMassSymlinks(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	toyboxMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "toybox",
		Properties: map[string]interface{}{
			"name":     "toybox",
			"srcs":     []interface{}{"main.c"},
			"symlinks": []interface{}{"cat", "ls", "grep"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{toyboxMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// Verify rule symlink is emitted
	if !strings.Contains(content, "rule symlink") {
		t.Errorf("Expected 'rule symlink' in build.ninja, got:\n%s", content)
	}

	// Verify symlink build edges
	for _, alias := range []string{"cat", "ls", "grep"} {
		expectedEdge := "build " + filepath.Join("out", "bin", alias) + ": symlink " + filepath.Join("out", "bin", "toybox")
		if !strings.Contains(content, expectedEdge) {
			t.Errorf("Expected edge %q, got:\n%s", expectedEdge, content)
		}
		expectedTarget := "symlink_target = toybox"
		if !strings.Contains(content, expectedTarget) {
			t.Errorf("Expected variable %q, got:\n%s", expectedTarget, content)
		}
	}
}

func TestSymlinkPreferredArch(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	appProcessMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "app_process64",
		Properties: map[string]interface{}{
			"name":                   "app_process64",
			"srcs":                   []interface{}{"app_main.cpp"},
			"symlink_preferred_arch": true,
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{appProcessMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	expectedEdge := "build " + filepath.Join("out", "bin", "app_process") + ": symlink " + filepath.Join("out", "bin", "app_process64")
	if !strings.Contains(content, expectedEdge) {
		t.Errorf("Expected edge %q, got:\n%s", expectedEdge, content)
	}
	expectedTarget := "symlink_target = app_process64"
	if !strings.Contains(content, expectedTarget) {
		t.Errorf("Expected variable %q, got:\n%s", expectedTarget, content)
	}
}

func TestInstallSymlink(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	symMod := &eval.EvaluatedModule{
		Type: "install_symlink",
		Name: "linker_asan_link",
		Properties: map[string]interface{}{
			"name":               "linker_asan_link",
			"installed_location": "bin/linker_asan",
			"symlink_target":     "/apex/com.android.runtime/bin/linker",
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{symMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	expectedEdge := "build " + filepath.Join("out", "bin", "linker_asan") + ": symlink"
	if !strings.Contains(content, expectedEdge) {
		t.Errorf("Expected edge %q, got:\n%s", expectedEdge, content)
	}
	expectedTarget := "symlink_target = /apex/com.android.runtime/bin/linker"
	if !strings.Contains(content, expectedTarget) {
		t.Errorf("Expected variable %q, got:\n%s", expectedTarget, content)
	}
}

func TestPrebuiltMassSymlinks(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	shMod := &eval.EvaluatedModule{
		Type: "sh_binary",
		Name: "myscript",
		Properties: map[string]interface{}{
			"name":     "myscript",
			"src":      "myscript.sh",
			"symlinks": []interface{}{"alias_script"},
		},
	}

	etcMod := &eval.EvaluatedModule{
		Type: "prebuilt_etc",
		Name: "myconfig",
		Properties: map[string]interface{}{
			"name":     "myconfig",
			"src":      "myconfig.conf",
			"sub_dir":  "settings",
			"symlinks": []interface{}{"alias_conf"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{shMod, etcMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	expectedSh := "build " + filepath.Join("out", "bin", "alias_script") + ": symlink " + filepath.Join("out", "bin", "myscript")
	if !strings.Contains(content, expectedSh) {
		t.Errorf("Expected edge %q, got:\n%s", expectedSh, content)
	}
	expectedEtc := "build " + filepath.Join("out", "etc", "settings", "alias_conf") + ": symlink " + filepath.Join("out", "etc", "settings", "myconfig")
	if !strings.Contains(content, expectedEtc) {
		t.Errorf("Expected edge %q, got:\n%s", expectedEtc, content)
	}
}

func TestArtCcLibraryNinjaGeneration(t *testing.T) {
	bp := `
art_cc_defaults {
    name: "vixl-arm",
    codegen: {
        arm: {
            srcs: ["src/aarch32/assembler-aarch32.cc"],
            cppflags: ["-DVIXL_INCLUDE_TARGET_T32"],
        },
    },
}

art_cc_defaults {
    name: "vixl-arm64",
    codegen: {
        arm64: {
            srcs: ["src/aarch64/assembler-aarch64.cc"],
            cppflags: ["-DVIXL_INCLUDE_SIMULATOR_AARCH64", "-DVIXL_INCLUDE_TARGET_A64"],
        },
    },
}

art_cc_library {
    name: "libvixl",
    defaults: ["vixl-arm", "vixl-arm64"],
    srcs: ["src/code-buffer-vixl.cc"],
}
`
	ctx := eval.NewContext(nil, "x86_64")
	// Target is x86_64 with ART_TARGET_CODEGEN_ARCHS enabling ARM and ARM64
	ctx.TargetCodegenArches = []string{"arm", "arm64", "x86", "x86_64"}
	ast, errs := parser.Parse("Android.bp", strings.NewReader(bp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.TargetArch = "x86_64"
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	if err := gen.Generate(ctx.Modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// Verify libvixl.so and libvixl.a are real targets with link_shared and archive_static
	expectedShared := filepath.Join("out", "lib64", "libvixl.so")
	expectedStatic := filepath.Join("out", "lib64", "libvixl.a")
	if !strings.Contains(content, "build "+expectedShared+": link_shared") {
		t.Errorf("Expected link_shared for %s, got:\n%s", expectedShared, content)
	}
	if !strings.Contains(content, "build "+expectedStatic+": archive_static") {
		t.Errorf("Expected archive_static for %s, got:\n%s", expectedStatic, content)
	}

	// Verify that phony fallbacks are NOT emitted for libvixl
	if strings.Contains(content, "build "+expectedShared+": phony") {
		t.Errorf("Did not expect phony rule for %s", expectedShared)
	}
	if strings.Contains(content, "build "+expectedStatic+": phony") {
		t.Errorf("Did not expect phony rule for %s", expectedStatic)
	}

	// Verify compilation of AArch64 simulator sources
	expectedA64Obj := filepath.Join("out", "obj", "libvixl", "src", "aarch64", "assembler-aarch64.o")
	if !strings.Contains(content, "build "+expectedA64Obj+": cxx_compile") {
		t.Errorf("Expected compile rule for %s, got:\n%s", expectedA64Obj, content)
	}
}

func TestAssemblerPipelineAndAsflags(t *testing.T) {
	bp := `
cc_library_static {
    name: "libbionic_asm",
    srcs: ["bionic.c", "arch_arm64.S"],
    cflags: ["-include freebsd-compat.h"],
    asflags: ["-D__ASSEMBLY__", "-DTEST_ASM_FLAG"],
}
`
	ctx := eval.NewContext(nil, "arm64")
	ast, errs := parser.Parse("Android.bp", strings.NewReader(bp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)
	if err := gen.Generate(ctx.Modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Verify as_compile rule exists
	if !strings.Contains(content, "rule as_compile") {
		t.Fatalf("Expected rule as_compile definition, got:\n%s", content)
	}

	// 2. Verify bionic.c uses cc_compile and has -include freebsd-compat.h
	cObj := filepath.Join("out", "obj", "libbionic_asm", "bionic.o")
	if !strings.Contains(content, "build "+cObj+": cc_compile bionic.c") {
		t.Errorf("Expected cc_compile for %s, got:\n%s", cObj, content)
	}
	if !strings.Contains(content, "-include freebsd-compat.h") {
		t.Errorf("Expected -include freebsd-compat.h in cflags")
	}

	// 3. Verify arch_arm64.S uses as_compile and has asflags with -D__ASSEMBLY__ and -DTEST_ASM_FLAG
	sObj := filepath.Join("out", "obj", "libbionic_asm", "arch_arm64.o")
	if !strings.Contains(content, "build "+sObj+": as_compile arch_arm64.S") {
		t.Errorf("Expected as_compile for %s, got:\n%s", sObj, content)
	}
	if !strings.Contains(content, "asflags = ") || !strings.Contains(content, "-DTEST_ASM_FLAG") {
		t.Errorf("Expected -DTEST_ASM_FLAG in asflags, got:\n%s", content)
	}

	// 4. Verify that .S build edge does NOT contain C-specific -include freebsd-compat.h
	edgeIdx := strings.Index(content, "build "+sObj+": as_compile")
	if edgeIdx != -1 {
		edgeSlice := content[edgeIdx:]
		nextEdge := strings.Index(edgeSlice[1:], "\nbuild ")
		if nextEdge != -1 {
			edgeSlice = edgeSlice[:nextEdge+1]
		}
		if strings.Contains(edgeSlice, "freebsd-compat.h") {
			t.Errorf("Assembly build edge should not contain C headers, got:\n%s", edgeSlice)
		}
	}
}

func TestCcObjectAndPartialLink(t *testing.T) {
	bp := `
cc_object {
    name: "crtbrand",
    srcs: ["crtbrand.S"],
}

cc_object {
    name: "crtbegin_so",
    srcs: ["crtbegin.c"],
    objs: ["crtbrand"],
}
`
	ctx := eval.NewContext(nil, "arm64")
	ast, errs := parser.Parse("Android.bp", strings.NewReader(bp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)
	if err := gen.Generate(ctx.Modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Verify partial_link rule exists
	if !strings.Contains(content, "rule partial_link") {
		t.Fatalf("Expected rule partial_link definition, got:\n%s", content)
	}

	// 2. Verify crtbrand.S is compiled with as_compile
	brandObjSrc := filepath.Join("out", "obj", "crtbrand.src", "crtbrand.o")
	if !strings.Contains(content, "build "+brandObjSrc+": as_compile crtbrand.S") {
		t.Errorf("Expected as_compile for %s, got:\n%s", brandObjSrc, content)
	}

	// 3. Verify crtbegin_so.o uses partial_link combining crtbegin.o and crtbrand.o
	crtbeginFinal := filepath.Join("out", "obj", "crtbegin_so", "crtbegin_so.o")
	if !strings.Contains(content, "build "+crtbeginFinal+": partial_link") {
		t.Errorf("Expected partial_link for %s, got:\n%s", crtbeginFinal, content)
	}
}

func TestCompositeStaticArchiveMRI(t *testing.T) {
	bp := `
cc_library_static {
    name: "libc_bionic",
    srcs: ["bionic.c"],
}

cc_library_static {
    name: "libc_dns",
    srcs: ["dns.c"],
}

cc_library_static {
    name: "libc",
    whole_static_libs: ["libc_bionic", "libc_dns"],
}
`
	ctx := eval.NewContext(nil, "arm64")
	ast, errs := parser.Parse("Android.bp", strings.NewReader(bp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)
	if err := gen.Generate(ctx.Modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Verify ar_mri rule exists
	if !strings.Contains(content, "rule ar_mri") {
		t.Fatalf("Expected rule ar_mri definition, got:\n%s", content)
	}

	// 2. Verify libc.a is generated using ar_mri
	libcArchive := filepath.Join("out", "lib64", "libc.a")
	if !strings.Contains(content, "build "+libcArchive+": ar_mri") {
		t.Errorf("Expected ar_mri for %s, got:\n%s", libcArchive, content)
	}

	// 3. Verify MRI script contains ADDLIB for both sub-archives
	bionicArchive := filepath.Join("out", "lib64", "libc_bionic.a")
	dnsArchive := filepath.Join("out", "lib64", "libc_dns.a")
	if !strings.Contains(content, "ADDLIB "+bionicArchive) {
		t.Errorf("Expected ADDLIB %s in MRI script, got:\n%s", bionicArchive, content)
	}
	if !strings.Contains(content, "ADDLIB "+dnsArchive) {
		t.Errorf("Expected ADDLIB %s in MRI script, got:\n%s", dnsArchive, content)
	}
}

func TestBareMetalLinker64(t *testing.T) {
	bp := `
cc_binary {
    name: "linker",
    stem: "linker64",
    srcs: ["linker_main.cpp"],
    nocrt: true,
    ldflags: ["-shared", "-Wl,-Bsymbolic", "-Wl,--exclude-libs,ALL", "-Wl,-soname,ld-android.so"],
    static_libs: ["libc_nomalloc"],
}
`
	ctx := eval.NewContext(nil, "arm64")
	ast, errs := parser.Parse("Android.bp", strings.NewReader(bp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)
	if err := gen.Generate(ctx.Modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Output binary should respect stem "linker64"
	expectedTarget := filepath.Join("out", "bin", "linker64")
	if !strings.Contains(content, "build "+expectedTarget+": link_binary") {
		t.Errorf("Expected link_binary for %s, got:\n%s", expectedTarget, content)
	}

	// 2. Verify bare-metal ldflags: -nostartfiles and -Wl,-Bsymbolic
	if !strings.Contains(content, "-nostartfiles") {
		t.Errorf("Expected -nostartfiles in ldflags due to nocrt: true, got:\n%s", content)
	}
	if !strings.Contains(content, "-Wl,-Bsymbolic") {
		t.Errorf("Expected -Wl,-Bsymbolic in ldflags, got:\n%s", content)
	}
}

func TestAuthenticStaticPieLinker64(t *testing.T) {
	bp := `
cc_binary {
    name: "linker",
    srcs: ["linker_main.cpp"],
    multilib: {
        lib64: {
            suffix: "64",
        },
    },
    static_executable: true,
    nocrt: true,
    prefix_symbols: "__dl_",
    ldflags: [
        "-shared",
        "-Wl,-Bsymbolic",
        "-Wl,--exclude-libs,ALL",
        "-Wl,-soname,ld-android.so",
    ],
    static_libs: ["libc_nomalloc"],
}
`
	ctx := eval.NewContext(nil, "x86_64")
	ast, errs := parser.Parse("Android.bp", strings.NewReader(bp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	opts.APILevel = 34
	gen := New(opts, nw, nil)
	if err := gen.Generate(ctx.Modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Multilib lib64 suffix -> linker64
	expectedUnprefixed := filepath.Join("out", "obj", "linker64.unprefixed")
	expectedFinalTarget := filepath.Join("out", "bin", "linker64")

	if !strings.Contains(content, "build "+expectedUnprefixed+": link_binary") {
		t.Errorf("Expected link_binary for unprefixed target %s, got:\n%s", expectedUnprefixed, content)
	}

	// 2. prefix_symbols objcopy step
	if !strings.Contains(content, "build "+expectedFinalTarget+": prefix_symbols "+expectedUnprefixed) {
		t.Errorf("Expected prefix_symbols rule from %s to %s, got:\n%s", expectedUnprefixed, expectedFinalTarget, content)
	}
	if !strings.Contains(content, "prefix = __dl_") {
		t.Errorf("Expected prefix = __dl_ in prefix_symbols edge, got:\n%s", content)
	}

	// 3. Static-PIE gating: -shared must be present, but -static must be suppressed
	if !strings.Contains(content, "-shared") {
		t.Errorf("Expected -shared in ldflags, got:\n%s", content)
	}
	// Check that -static alone as a token is not in ldflags
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "ldflags =") {
			tokens := strings.Fields(line)
			for _, tok := range tokens {
				if tok == "-static" {
					t.Errorf("Found forbidden -static in static-pie ldflags: %s", line)
				}
			}
		}
	}

	// 4. nocrt: true -> -nostdlib -nostartfiles
	if !strings.Contains(content, "-nostartfiles") || !strings.Contains(content, "-nostdlib") {
		t.Errorf("Expected -nostdlib and -nostartfiles in ldflags, got:\n%s", content)
	}

	// 5. Relocation packing for API >= 30
	if !strings.Contains(content, "-Wl,--pack-dyn-relocs=android+relr") {
		t.Errorf("Expected -Wl,--pack-dyn-relocs=android+relr in ldflags, got:\n%s", content)
	}

	// 6. Symlink alias "linker" -> "linker64"
	expectedSymlink := filepath.Join("out", "bin", "linker")
	if !strings.Contains(content, "build "+expectedSymlink+": symlink "+expectedFinalTarget) {
		t.Errorf("Expected symlink alias %s -> %s, got:\n%s", expectedSymlink, expectedFinalTarget, content)
	}
}

func TestNdkLibraryVersionScript(t *testing.T) {
	bp := `
ndk_library {
    name: "libc",
    symbol_file: "libc.map.txt",
    first_version: "9",
}

cc_library {
    name: "libc",
    srcs: ["libc_dummy.c"],
}
`
	ctx := eval.NewContext(nil, "arm64")
	ast, errs := parser.Parse("Android.bp", strings.NewReader(bp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)
	if err := gen.Generate(ctx.Modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Verify gen_version_script rule exists
	if !strings.Contains(content, "rule gen_version_script") {
		t.Fatalf("Expected rule gen_version_script definition, got:\n%s", content)
	}

	// 2. Verify version_script output target
	vsOut := filepath.Join("out", "gen", "libc", "libc.version_script")
	if !strings.Contains(content, "build "+vsOut+": gen_version_script libc.map.txt") {
		t.Errorf("Expected gen_version_script for %s, got:\n%s", vsOut, content)
	}

	// 3. Verify companion cc_library links with -Wl,--version-script
	if !strings.Contains(content, "-Wl,--version-script="+vsOut) {
		t.Errorf("Expected companion cc_library to include version script flag, got:\n%s", content)
	}
}

func TestIncludeRootPathResolution(t *testing.T) {
	tmpDir := t.TempDir()
	mockHdrDir := filepath.Join(tmpDir, "bionic", "libc", "include")
	if err := os.MkdirAll(mockHdrDir, 0755); err != nil {
		t.Fatalf("Failed to create mock dir: %v", err)
	}

	bp := `
cc_library_static {
    name: "libwith_root_includes",
    srcs: ["test.c"],
    include_dirs: ["bionic/libc/include"],
    cflags: ["-Ibionic/libc/include"],
}
`
	ctx := eval.NewContext(nil, "arm64")
	ast, errs := parser.Parse("Android.bp", strings.NewReader(bp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.IncludeRoot = tmpDir
	gen := New(opts, nw, nil)
	if err := gen.Generate(ctx.Modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// Verify that the include path was resolved to the mock root directory
	expectedInc := "-I" + mockHdrDir
	if !strings.Contains(content, expectedInc) {
		t.Errorf("Expected %s in include paths, got:\n%s", expectedInc, content)
	}
}

func TestLibDir32Vs64Bit(t *testing.T) {
	opts64 := DefaultOptions(".", "out")
	opts64.TargetArch = "x86_64"
	gen64 := New(opts64, nil, nil)
	if gen64.libDir() != filepath.Join("out", "lib64") {
		t.Errorf("Expected out/lib64 for x86_64, got %s", gen64.libDir())
	}

	opts32 := DefaultOptions(".", "out")
	opts32.TargetArch = "x86"
	gen32 := New(opts32, nil, nil)
	if gen32.libDir() != filepath.Join("out", "lib") {
		t.Errorf("Expected out/lib for x86, got %s", gen32.libDir())
	}

	optsArm := DefaultOptions(".", "out")
	optsArm.TargetArch = "arm"
	genArm := New(optsArm, nil, nil)
	if genArm.libDir() != filepath.Join("out", "lib") {
		t.Errorf("Expected out/lib for arm, got %s", genArm.libDir())
	}
}

func TestX32ArchSupport(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.TargetArch = "x32"
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libx32test",
		Properties: map[string]interface{}{
			"name": "libx32test",
			"srcs": []interface{}{"a.c", "b.S", "c.cpp"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	ninjaContent := buf.String()

	// -mx32 must reach C, C++ and assembly compile flags
	ccIdx := strings.Index(ninjaContent, "build out/obj/libx32test/a.o: cc_compile")
	if ccIdx < 0 {
		t.Fatalf("Expected cc_compile edge for a.c")
	}
	if !strings.Contains(ninjaContent[ccIdx:], "-mx32") {
		t.Errorf("Expected -mx32 in C compile flags")
	}
	cxxIdx := strings.Index(ninjaContent, "build out/obj/libx32test/c.o: cxx_compile")
	if cxxIdx < 0 {
		t.Fatalf("Expected cxx_compile edge for c.cpp")
	}
	if !strings.Contains(ninjaContent[cxxIdx:], "-mx32") {
		t.Errorf("Expected -mx32 in C++ compile flags")
	}
	asIdx := strings.Index(ninjaContent, "build out/obj/libx32test/b.o: as_compile")
	if asIdx < 0 {
		t.Fatalf("Expected as_compile edge for b.S")
	}
	if !strings.Contains(ninjaContent[asIdx:], "-mx32") {
		t.Errorf("Expected -mx32 in assembly flags")
	}

	// Link flags and glibc multilib layout
	if !strings.Contains(ninjaContent, "out/libx32/libx32test.so") {
		t.Errorf("Expected out/libx32/ output layout for x32")
	}
	linkIdx := strings.Index(ninjaContent, "out/libx32/libx32test.so: link_shared")
	if linkIdx < 0 {
		t.Fatalf("Expected link_shared edge for libx32test.so")
	}
	if !strings.Contains(ninjaContent[linkIdx:], "-mx32") {
		t.Errorf("Expected -mx32 in link flags")
	}

	// Triple mapping for the x32 ABI
	if got := ndk.ArchitectureToTriple("x32"); got != "x86_64-linux-gnux32" {
		t.Errorf("Expected x86_64-linux-gnux32 triple for x32, got %s", got)
	}
}

func TestSisoRuleBindings(t *testing.T) {
	newOutput := func(siso, sisoRemote bool) string {
		var buf bytes.Buffer
		nw := ninja.NewWriter(&buf)
		opts := DefaultOptions(".", "out")
		opts.AllowMissingDeps = true
		opts.Siso = siso
		opts.SisoRemote = sisoRemote
		gen := New(opts, nw, nil)
		mod := &eval.EvaluatedModule{
			Type: "cc_library",
			Name: "libsiso",
			Properties: map[string]interface{}{
				"name": "libsiso",
				"srcs": []interface{}{"a.c"},
			},
		}
		if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
			t.Fatalf("Generate failed: %v", err)
		}
		return buf.String()
	}

	// Without -siso: no Siso bindings anywhere (upstream ninja compat)
	plain := newOutput(false, false)
	for _, binding := range []string{"restat_content", "remote_enabled", "sandbox_disabled", "cache_disabled", "phony_output"} {
		if strings.Contains(plain, binding) {
			t.Errorf("Expected no %s binding without -siso", binding)
		}
	}

	// With -siso: deterministic rules get restat_content, host-tool bash rules
	// get sandbox_disabled, link rules stay local
	sisoOut := newOutput(true, false)
	if !strings.Contains(sisoOut, "restat_content = 1") {
		t.Errorf("Expected restat_content bindings with -siso")
	}
	if !strings.Contains(sisoOut, "sandbox_disabled = true") {
		t.Errorf("Expected sandbox_disabled bindings with -siso")
	}
	if strings.Contains(sisoOut, "remote_enabled") {
		t.Errorf("remote_enabled must not be emitted without -siso-remote")
	}
	for _, rule := range []string{"protoc", "genrule_cmd", "ar_mri", "gen_version_script", "archive_static", "symlink", "copy\n"} {
		ruleIdx := strings.Index(sisoOut, "rule "+strings.TrimSpace(rule))
		if ruleIdx < 0 {
			continue // rule not emitted for this module set
		}
		nextRule := strings.Index(sisoOut[ruleIdx+1:], "\nrule ")
		section := sisoOut[ruleIdx:]
		if nextRule >= 0 {
			section = sisoOut[ruleIdx : ruleIdx+1+nextRule]
		}
		if !strings.Contains(section, "restat_content = 1") {
			t.Errorf("Expected restat_content on rule %s", strings.TrimSpace(rule))
		}
	}

	// With -siso-remote: pure compile actions are remote_enabled
	remoteOut := newOutput(true, true)
	for _, rule := range []string{"cc_compile", "cxx_compile", "as_compile"} {
		ruleIdx := strings.Index(remoteOut, "rule "+rule+"\n")
		if ruleIdx < 0 {
			t.Fatalf("Expected rule %s emitted", rule)
		}
		nextRule := strings.Index(remoteOut[ruleIdx+1:], "\nrule ")
		section := remoteOut[ruleIdx:]
		if nextRule >= 0 {
			section = remoteOut[ruleIdx : ruleIdx+1+nextRule]
		}
		if !strings.Contains(section, "remote_enabled = true") {
			t.Errorf("Expected remote_enabled on rule %s with -siso-remote", rule)
		}
	}
	linkIdx := strings.Index(remoteOut, "rule link_shared")
	if linkIdx >= 0 && strings.Contains(remoteOut[linkIdx:linkIdx+400], "remote_enabled") {
		t.Errorf("link_shared must stay local")
	}
}

func TestWriteSisoConfig(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.Siso = true
	opts.NDKDir = "/opt/android-ndk"
	opts.ClangPath = "/opt/android-ndk/toolchains/llvm/prebuilt/linux-x86_64/bin/x86_64-linux-android34-clang"
	opts.SysrootDir = "/opt/android-ndk/toolchains/llvm/prebuilt/linux-x86_64/sysroot"
	gen := New(opts, nw, nil)

	var star bytes.Buffer
	if err := gen.WriteSisoConfig(&star); err != nil {
		t.Fatalf("WriteSisoConfig failed: %v", err)
	}
	content := star.String()
	for _, fragment := range []string{
		"def init(ctx):",
		`load("@builtin//encoding.star", "json")`,
		`load("@builtin//struct.star", "module")`,
		"step_config = json.encode(step_config)",
		"handlers = {},",
		"filegroups = {},",
		`"action": "^(link_shared|link_binary|partial_link|archive_static|ar_mri)$"`,
		`"action": "^(cc_compile|cxx_compile|as_compile|cc_preprocess|cxx_preprocess)$"`,
		`"input_root_absolute_path": True,`,
	} {
		if !strings.Contains(content, fragment) {
			t.Errorf("Expected %q in generated siso.star", fragment)
		}
	}
	if !strings.Contains(content, "/opt/android-ndk/toolchains/llvm/prebuilt/linux-x86_64/bin") {
		t.Errorf("Expected NDK toolchain hook comment")
	}
	if !strings.Contains(content, "/opt/android-ndk/toolchains/llvm/prebuilt/linux-x86_64/sysroot") {
		t.Errorf("Expected sysroot in toolchain hook")
	}
}

func TestTargetTripleInjectionForPlainCompilers(t *testing.T) {
	genOutput := func(mutate func(*Options)) string {
		var buf bytes.Buffer
		nw := ninja.NewWriter(&buf)
		opts := DefaultOptions(".", "out")
		opts.AllowMissingDeps = true
		mutate(&opts)
		gen := New(opts, nw, nil)
		mod := &eval.EvaluatedModule{
			Type: "cc_library",
			Name: "libtriple",
			Properties: map[string]interface{}{
				"name": "libtriple",
				"srcs": []interface{}{"a.c"},
			},
		}
		if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
			t.Fatalf("Generate failed: %v", err)
		}
		return buf.String()
	}

	// Plain clang in target mode: -target triple must be injected so arm64
	// servers / Termux cross-target Android instead of the build host ABI.
	out := genOutput(func(o *Options) {})
	if !strings.Contains(out, "--target=aarch64-linux-android") {
		t.Errorf("Expected -target injection for plain clang in target mode")
	}

	// Explicit sysroot: --sysroot must accompany the triple.
	out = genOutput(func(o *Options) { o.SysrootDir = "/opt/android-sysroot" })
	if !strings.Contains(out, "--sysroot=/opt/android-sysroot") {
		t.Errorf("Expected --sysroot injection when SysrootDir set")
	}

	// NDK wrapper compilers already encode the target: no injection.
	out = genOutput(func(o *Options) {
		o.ClangPath = "/opt/android-ndk/toolchains/llvm/prebuilt/linux-x86_64/bin/x86_64-linux-android34-clang"
		o.ClangCxxPath = "/opt/android-ndk/toolchains/llvm/prebuilt/linux-x86_64/bin/x86_64-linux-android34-clang++"
		o.SysrootDir = "/opt/android-ndk/toolchains/llvm/prebuilt/linux-x86_64/sysroot"
	})
	if strings.Contains(out, "--target=aarch64-linux-android") {
		t.Errorf("Ninja wrapper compiler must not receive redundant -target flags")
	}
	if strings.Contains(out, "--sysroot=") {
		t.Errorf("NDK wrapper must not receive redundant --sysroot flags")
	}

	// Host mode: no Android triple injection.
	out = genOutput(func(o *Options) { o.IsHost = true })
	if strings.Contains(out, "--target=aarch64-linux-android") {
		t.Errorf("Host mode must not inject Android target triple")
	}

	// Injection must reach linker flags too, and dedup with module cflags
	// carrying the same pair must not duplicate it.
	out = genOutput(func(o *Options) {})
	linkIdx := strings.Index(out, "out/lib64/libtriple.so: link_shared")
	if linkIdx < 0 {
		t.Fatalf("Expected link_shared edge")
	}
	if !strings.Contains(out[linkIdx:], "--target=aarch64-linux-android") {
		t.Errorf("Expected -target in link flags")
	}

	// Auto-injection with TargetArch="x86_64" and APILevel=34 when TargetTriple is empty:
	out = genOutput(func(o *Options) {
		o.TargetArch = "x86_64"
		o.TargetTriple = ""
		o.APILevel = 34
	})
	if !strings.Contains(out, "--target=x86_64-linux-android34") {
		t.Errorf("Expected auto-injected --target=x86_64-linux-android34, got: %s", out)
	}

	// User ExtraCflags with -target= or --target= deduplicates and does not emit duplicate or single-dash -target=
	out = genOutput(func(o *Options) {
		o.TargetArch = "x86_64"
		o.APILevel = 34
		o.ExtraCflags = []string{"-target=x86_64-linux-android34", "-O2"}
	})
	if strings.Contains(out, " -target=") {
		t.Errorf("Single-dash -target= must never be emitted; got: %s", out)
	}
	if strings.Count(out, "--target=x86_64-linux-android34") == 0 {
		t.Errorf("Expected normalized --target=x86_64-linux-android34")
	}
	// User override: user specified a different target in ExtraCflags
	out = genOutput(func(o *Options) {
		o.TargetArch = "x86_64"
		o.APILevel = 34
		o.ExtraCflags = []string{"--target=x86_64-linux-android35"}
	})
	if strings.Contains(out, "--target=x86_64-linux-android34") {
		t.Errorf("User flag override must supersede auto-injected target triple")
	}
	if !strings.Contains(out, "--target=x86_64-linux-android35") {
		t.Errorf("User flag --target=x86_64-linux-android35 must be present")
	}
}

func TestTargetDedupAndNormalization(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected []string
	}{
		{
			name:     "single dash -target= normalized to --target=",
			input:    []string{"-target=x86_64-linux-android34", "-O2"},
			expected: []string{"--target=x86_64-linux-android34", "-O2"},
		},
		{
			name:     "dedup auto-injected with user single-dash -target=",
			input:    []string{"--target=x86_64-linux-android34", "-Wall", "-target=x86_64-linux-android34"},
			expected: []string{"--target=x86_64-linux-android34", "-Wall"},
		},
		{
			name:     "dedup auto-injected with user double-dash --target=",
			input:    []string{"--target=x86_64-linux-android34", "-Wall", "--target=x86_64-linux-android34"},
			expected: []string{"--target=x86_64-linux-android34", "-Wall"},
		},
		{
			name:     "dedup compound -target <arg>",
			input:    []string{"--target=x86_64-linux-android34", "-Wall", "-target", "x86_64-linux-android34"},
			expected: []string{"--target=x86_64-linux-android34", "-Wall"},
		},
		{
			name:     "user override target wins",
			input:    []string{"--target=x86_64-linux-android34", "-Wall", "--target=x86_64-linux-android35"},
			expected: []string{"--target=x86_64-linux-android35", "-Wall"},
		},
		{
			name:     "sysroot normalization and dedup",
			input:    []string{"--sysroot=/opt/sysroot", "-O2", "-sysroot=/opt/sysroot"},
			expected: []string{"--sysroot=/opt/sysroot", "-O2"},
		},
		{
			name:     "compound sysroot normalized",
			input:    []string{"-sysroot", "/opt/sysroot", "-O2"},
			expected: []string{"--sysroot=/opt/sysroot", "-O2"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dedup(tc.input)
			if len(got) != len(tc.expected) {
				t.Fatalf("dedup(%v) = %v (len %d), want %v (len %d)", tc.input, got, len(got), tc.expected, len(tc.expected))
			}
			for i := range got {
				if got[i] != tc.expected[i] {
					t.Errorf("dedup[%d] = %q, want %q", i, got[i], tc.expected[i])
				}
			}
		})
	}
}

func TestBpfModule(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "bpf",
		Name: "test_progs",
		Properties: map[string]interface{}{
			"name":   "test_progs",
			"srcs":   []interface{}{"progs.c"},
			"cflags": []interface{}{"-DBPF_TEST"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	out := buf.String()

	// Compile rule targets the BPF backend; edge carries canonical flags
	if !strings.Contains(out, "command = $cc --target=bpf -MD -MF $out.d $cflags -c $in -o $out") {
		t.Errorf("Expected bpf_compile rule with --target=bpf")
	}
	compileIdx := strings.Index(out, "build out/obj/test_progs.bpf/progs.o: bpf_compile")
	if compileIdx < 0 {
		t.Fatalf("Expected bpf_compile edge")
	}
	sectionEnd := compileIdx + 600
	if sectionEnd > len(out) {
		sectionEnd = len(out)
	}
	section := out[compileIdx:sectionEnd]
	for _, flag := range []string{"-nostdlibinc", "-DBPF_TEST", "-g", "bionic/libc/kernel/uapi"} {
		if !strings.Contains(section, flag) {
			t.Errorf("Expected %q in bpf cflags", flag)
		}
	}

	// Default btf=true strips and stages under etc/bpf
	stripIdx := strings.Index(out, "build out/etc/bpf/progs.o: bpf_strip")
	if stripIdx < 0 {
		t.Fatalf("Expected bpf_strip edge to out/etc/bpf/")
	}
	if !strings.Contains(out, "--remove-section=.rel.BTF") {
		t.Errorf("Expected BTF section removal in strip rule")
	}

	// btf: false keeps unstripped objects under obj dir only
	buf.Reset()
	gen2 := New(opts, ninja.NewWriter(&buf), nil)
	mod2 := &eval.EvaluatedModule{
		Type: "bpf",
		Name: "nobtf",
		Properties: map[string]interface{}{
			"name":    "nobtf",
			"srcs":    []interface{}{"x.c"},
			"btf":     false,
			"sub_dir": "overlay",
		},
	}
	if err := gen2.Generate([]*eval.EvaluatedModule{mod2}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	out2 := buf.String()
	if strings.Contains(out2, ": bpf_strip ") {
		t.Errorf("btf: false must not strip")
	}
	if strings.Contains(out2, " -g") && strings.Contains(out2, "nobtf") {
		// -g only emitted with btf enabled; check the cflags line specifically
		if cIdx := strings.Index(out2, "cflags ="); cIdx >= 0 && strings.Contains(out2[cIdx:cIdx+400], " -g") {
			t.Errorf("btf: false must not add -g")
		}
	}
	if !strings.Contains(out2, "out/etc/bpf/overlay") {
		t.Errorf("Expected sub_dir staging under out/etc/bpf/overlay")
	}
}

func TestSyspropLibrary(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	sysprop := &eval.EvaluatedModule{
		Type: "sysprop_library",
		Name: "SurfaceFlingerProperties",
		Properties: map[string]interface{}{
			"name": "SurfaceFlingerProperties",
			"srcs": []interface{}{"SurfaceFlingerProperties.sysprop"},
		},
	}
	consumer := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libsurface",
		Properties: map[string]interface{}{
			"name":        "libsurface",
			"srcs":        []interface{}{"surface.cpp"},
			"shared_libs": []interface{}{"SurfaceFlingerProperties"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{sysprop, consumer}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	out := buf.String()

	// Codegen via sysprop-cli with env override
	if !strings.Contains(out, "build out/gen/SurfaceFlingerProperties/SurfaceFlingerProperties.sysprop.cpp out/gen/SurfaceFlingerProperties/SurfaceFlingerProperties.sysprop.h: sysprop_cpp SurfaceFlingerProperties.sysprop") {
		t.Errorf("Expected sysprop_cpp codegen edge")
	}
	if !strings.Contains(out, "sysprop_cpp") {
		t.Errorf("Expected sysprop_cpp invocation")
	}

	// Compiled into lib<name>.so/.a with implicit runtime deps
	if !strings.Contains(out, "out/lib64/libSurfaceFlingerProperties.so: link_shared") {
		t.Errorf("Expected libSurfaceFlingerProperties.so link edge")
	}
	if !strings.Contains(out, "-lSurfaceFlingerProperties") {
		t.Errorf("Expected consumer -lSurfaceFlingerProperties link flag")
	}
	if !strings.Contains(out, "-lbase") {
		t.Errorf("Expected implicit -lbase runtime link")
	}

	// Consumer receives the generated header dir on its include path
	ccIdx := strings.Index(out, "build out/obj/libsurface/surface.o: cxx_compile")
	if ccIdx < 0 {
		t.Fatalf("Expected consumer compile edge")
	}
	if !strings.Contains(out[ccIdx:], "-Iout/gen/SurfaceFlingerProperties") {
		t.Errorf("Expected sysprop gen dir on consumer include path")
	}
}

func TestSyspropSourcesInCcModules(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libsysprop_user",
		Properties: map[string]interface{}{
			"name": "libsysprop_user",
			"srcs": []interface{}{"MyProps.sysprop", "impl.cpp"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	out := buf.String()

	if !strings.Contains(out, "build out/gen/libsysprop_user/MyProps.sysprop.cpp out/gen/libsysprop_user/MyProps.sysprop.h: sysprop_cpp MyProps.sysprop") {
		t.Errorf("Expected inline sysprop codegen edge")
	}
	if !strings.Contains(out, "build out/obj/libsysprop_user/MyProps.sysprop.o: cxx_compile out/gen/libsysprop_user/MyProps.sysprop.cpp") {
		t.Errorf("Expected generated source compilation")
	}
}

func prefixTestModules() []*eval.EvaluatedModule {
	libMod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libstage",
		Properties: map[string]interface{}{
			"name": "libstage",
			"srcs": []interface{}{"stage.cpp"},
		},
	}
	binMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "stagebin",
		Properties: map[string]interface{}{
			"name":        "stagebin",
			"srcs":        []interface{}{"main.cpp"},
			"shared_libs": []interface{}{"libstage"},
		},
	}
	return []*eval.EvaluatedModule{libMod, binMod}
}

// linkEdgeSection returns the build edge starting at edgeHead plus its
// variable assignments (everything up to the next build statement).
func linkEdgeSection(content, edgeHead string) string {
	idx := strings.Index(content, edgeHead)
	if idx < 0 {
		return ""
	}
	section := content[idx:]
	if next := strings.Index(section[1:], "\nbuild "); next >= 0 {
		section = section[:next+1]
	}
	return section
}

func TestPrefixRelativeDefaultUnchanged(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	if err := gen.Generate(prefixTestModules()); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if strings.Contains(content, "-Wl,-rpath") {
		t.Errorf("Relative mode must not emit rpath flags, got:\n%s", content)
	}
	if strings.Contains(content, ": copy_executable ") {
		t.Errorf("Relative mode must not emit staging copy_executable edges, got:\n%s", content)
	}
	if strings.Contains(content, ": copy ") {
		t.Errorf("Relative mode must not emit staging copy edges, got:\n%s", content)
	}
	if strings.Contains(content, "-L/") {
		t.Errorf("Relative mode must not emit absolute -L paths, got:\n%s", content)
	}
	if !strings.Contains(content, "build out/bin/stagebin: link_binary") {
		t.Errorf("Expected unchanged build output layout, got:\n%s", content)
	}
	if !strings.Contains(content, "build out/lib64/libstage.so: link_shared") {
		t.Errorf("Expected unchanged lib64 layout, got:\n%s", content)
	}
}

func TestPrefixRuntimeRpath(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.Prefix = "/system"
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	if err := gen.Generate(prefixTestModules()); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// Nothing is ever staged, installed or copied under the prefix: ninja
	// keeps building and outputting everything in the build-local out/.
	if strings.Contains(content, "build /system/") {
		t.Errorf("Prefix mode must not emit build edges under the prefix, got:\n%s", content)
	}
	// The prefix is a RUNTIME location only: link-time -L search stays exactly
	// as the pre--prefix behavior.
	if strings.Contains(content, "-L/system/lib64") {
		t.Errorf("Prefix mode must not emit -L search directories for the prefix, got:\n%s", content)
	}

	// Link edges (link_shared and link_binary) gain runtime library discovery
	// rpath flags: the global install location and the deploy-relative one.
	for _, edge := range []string{
		"build out/lib64/libstage.so: link_shared",
		"build out/bin/stagebin: link_binary",
	} {
		section := linkEdgeSection(content, edge)
		if section == "" {
			t.Fatalf("Expected edge %q", edge)
		}
		if !strings.Contains(section, "-Wl,-rpath,/system/lib64") {
			t.Errorf("Expected -Wl,-rpath,/system/lib64 on %q, got:\n%s", edge, section)
		}
		if !strings.Contains(section, "-Wl,-rpath,$$ORIGIN/../lib64") {
			t.Errorf("Expected -Wl,-rpath,$$ORIGIN/../lib64 on %q, got:\n%s", edge, section)
		}
	}

	// Build-time -L search is unchanged by prefix mode.
	section := linkEdgeSection(content, "build out/lib64/libstage.so: link_shared")
	if !strings.Contains(section, "-Lout/lib64") {
		t.Errorf("Expected unchanged -Lout/lib64 search dir on link edge, got:\n%s", section)
	}

	// Module target lists reference only build-local out/ outputs.
	gen2 := New(opts, ninja.NewWriter(&bytes.Buffer{}), nil)
	binTargets, err := gen2.generateCcBinary(
		&eval.EvaluatedModule{
			Type: "cc_binary",
			Name: "stagebin",
			Properties: map[string]interface{}{
				"name":        "stagebin",
				"srcs":        []interface{}{"main.cpp"},
				"shared_libs": []interface{}{"libstage"},
			},
		})
	if err != nil {
		t.Fatalf("generateCcBinary failed: %v", err)
	}
	libTargets, err := gen2.generateCcLibrary(
		&eval.EvaluatedModule{
			Type: "cc_library",
			Name: "libstage",
			Properties: map[string]interface{}{
				"name": "libstage",
				"srcs": []interface{}{"stage.cpp"},
			},
		})
	if err != nil {
		t.Fatalf("generateCcLibrary failed: %v", err)
	}
	for _, tg := range append(append([]string{}, binTargets...), libTargets...) {
		if filepath.IsAbs(tg) || !strings.HasPrefix(tg, "out"+string(filepath.Separator)) {
			t.Errorf("Prefix mode target lists must contain only out/ paths, got %q", tg)
		}
	}

	// Default targets keep referencing the build outputs only.
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "default ") && strings.Contains(line, "/system/") {
			t.Errorf("Default targets must not reference prefix paths: %s", line)
		}
	}
}

func TestPrefixX32(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.TargetArch = "x32"
	opts.Prefix = "/apex/com.android.art"
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libx32test",
		Properties: map[string]interface{}{
			"name": "libx32test",
			"srcs": []interface{}{"a.c"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// No staging edges into the APEX prefix; no link-time prefix search
	// directory either — the prefix is a RUNTIME location only.
	if strings.Contains(content, "build /apex/") {
		t.Errorf("Prefix mode must not emit build edges under the prefix, got:\n%s", content)
	}
	if strings.Contains(content, "-L/apex/com.android.art/libx32") {
		t.Errorf("Prefix mode must not emit -L search directories for the prefix, got:\n%s", content)
	}

	// Runtime rpath flags use the x32 libsub: the global APEX install
	// location and the deploy-relative $$ORIGIN form.
	section := linkEdgeSection(content, "build out/libx32/libx32test.so: link_shared")
	if section == "" {
		t.Fatalf("Expected link_shared edge for out/libx32/libx32test.so")
	}
	if !strings.Contains(section, "-Wl,-rpath,/apex/com.android.art/libx32") {
		t.Errorf("Expected -Wl,-rpath,/apex/com.android.art/libx32 on link edge, got:\n%s", section)
	}
	if !strings.Contains(section, "-Wl,-rpath,$$ORIGIN/../libx32") {
		t.Errorf("Expected -Wl,-rpath,$$ORIGIN/../libx32 on link edge, got:\n%s", section)
	}
}

func TestPrefixRelativeDotAndSlash(t *testing.T) {
	newContent := func(prefix string) string {
		var buf strings.Builder
		nw := ninja.NewWriter(&buf)
		opts := DefaultOptions(".", "out")
		opts.Prefix = prefix
		opts.AllowMissingDeps = true
		gen := New(opts, nw, nil)
		if err := gen.Generate(prefixTestModules()); err != nil {
			t.Fatalf("Generate failed for prefix %q: %v", prefix, err)
		}
		return buf.String()
	}

	for _, prefix := range []string{".", "/"} {
		content := newContent(prefix)
		if strings.Contains(content, "-Wl,-rpath") {
			t.Errorf("prefix %q: relative mode must not emit rpath flags, got:\n%s", prefix, content)
		}
		if strings.Contains(content, ": copy_executable ") {
			t.Errorf("prefix %q: relative mode must not emit staging copy_executable edges, got:\n%s", prefix, content)
		}
		if strings.Contains(content, ": copy ") {
			t.Errorf("prefix %q: relative mode must not emit staging copy edges, got:\n%s", prefix, content)
		}
		if strings.Contains(content, "-L/") {
			t.Errorf("prefix %q: relative mode must not emit absolute -L paths, got:\n%s", prefix, content)
		}
	}
}

// TestPrefixNinjaDryRun feeds the generated manifest to a real ninja dry run:
// the run succeeds and the expanded link command carries the runtime rpath
// flags — -Wl,-rpath,/system/lib64 and the ninja-escaped $$ORIGIN form that
// reaches the shell as $ORIGIN exactly once — without any prefix -L search
// directory.
func TestPrefixNinjaDryRun(t *testing.T) {
	ninjaBin, err := exec.LookPath("ninja")
	if err != nil {
		t.Skip("ninja not available for dry-run check")
	}
	tmp := t.TempDir()
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.Prefix = "/system"
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	depMod := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libdep",
		Properties: map[string]interface{}{
			"name": "libdep",
			"srcs": []interface{}{"dep.c"},
		},
	}
	binMod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "drybin",
		Properties: map[string]interface{}{
			"name":        "drybin",
			"srcs":        []interface{}{"main.c"},
			"static_libs": []interface{}{"libdep"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{depMod, binMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	buildFile := filepath.Join(tmp, "build.ninja")
	if err := os.WriteFile(buildFile, []byte(buf.String()), 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	// ninja (>=1.11) errors on missing inputs even with -n, so provide them.
	for _, src := range []string{"dep.c", "main.c"} {
		if err := os.WriteFile(filepath.Join(tmp, src), []byte("int impl(void) { return 0; }\n"), 0644); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
	}

	// -v: print expanded commands (plain -n only prints descriptions).
	cmd := exec.Command(ninjaBin, "-f", buildFile, "-n", "-v")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.Dir = tmp
	if err := cmd.Run(); err != nil {
		t.Fatalf("ninja -n dry run failed: %v\n%s", err, out.String())
	}

	var linkCmd string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, "-o out/bin/drybin") {
			linkCmd = line
			break
		}
	}
	if linkCmd == "" {
		t.Fatalf("Expected link command for out/bin/drybin in dry-run output, got:\n%s", out.String())
	}
	if !strings.Contains(linkCmd, "-Wl,-rpath,/system/lib64") {
		t.Errorf("Expected -Wl,-rpath,/system/lib64 in expanded link command, got:\n%s", linkCmd)
	}
	if n := strings.Count(linkCmd, "$ORIGIN"); n != 1 {
		t.Errorf("Expected $ORIGIN exactly once in expanded link command, got %d:\n%s", n, linkCmd)
	}
	if strings.Contains(out.String(), "-L/system/lib64") {
		t.Errorf("Expanded dry-run output must not contain -L/system/lib64, got:\n%s", out.String())
	}
}

func TestHidlInterfaceCodeGen(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	rootMod := &eval.EvaluatedModule{
		Type: "hidl_package_root",
		Name: "android.hidl",
		Properties: map[string]interface{}{
			"name": "android.hidl",
			"path": "transport",
		},
	}

	baseMod := &eval.EvaluatedModule{
		Type: "hidl_interface",
		Name: "android.hidl.base@1.0",
		Dir:  "transport/base/1.0",
		Properties: map[string]interface{}{
			"name":     "android.hidl.base@1.0",
			"root":     "android.hidl",
			"srcs":     []interface{}{"types.hal", "IBase.hal"},
			"gen_java": true,
		},
	}

	hidlbaseMod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libhidlbase",
		Properties: map[string]interface{}{
			"name":                     "libhidlbase",
			"srcs":                     []interface{}{"base/HidlInternal.cpp"},
			"generated_sources":        []interface{}{"android.hidl.base@1.0_genc++"},
			"generated_headers":        []interface{}{"android.hidl.base@1.0_genc++_headers"},
			"export_generated_headers": []interface{}{"android.hidl.base@1.0_genc++_headers"},
		},
	}

	javaConsumerMod := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "libcore_consumer",
		Properties: map[string]interface{}{
			"name": "libcore_consumer",
			"srcs": []interface{}{"Consumer.java"},
			"libs": []interface{}{"android.hidl.base-V1.0-java"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{rootMod, baseMod, hidlbaseMod, javaConsumerMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	out := buf.String()

	// 1. Missing dependencies check: base _genc++ and _genc++_headers must NOT be flagged as missing
	for _, missing := range gen.MissingDeps {
		if strings.Contains(missing, "android.hidl.base@1.0") {
			t.Errorf("HIDL target %s flagged as missing dependency", missing)
		}
	}

	// 2. C++ sources codegen edge
	if !strings.Contains(out, "build out/gen/android.hidl.base@1.0_genc++/android/hidl/base/1.0/BaseAll.cpp out/gen/android.hidl.base@1.0_genc++/android/hidl/base/1.0/types.cpp: hidl_cpp_sources transport/base/1.0/types.hal transport/base/1.0/IBase.hal") {
		t.Errorf("Expected hidl_cpp_sources build edge, got:\n%s", out)
	}
	if !strings.Contains(out, "options = -randroid.hidl:transport") {
		t.Errorf("Expected root option -randroid.hidl:transport, got:\n%s", out)
	}

	// 3. C++ headers codegen edge
	if !strings.Contains(out, "out/gen/android.hidl.base@1.0_genc++_headers/android/hidl/base/1.0/IBase.h") ||
		!strings.Contains(out, "out/gen/android.hidl.base@1.0_genc++_headers/android/hidl/base/1.0/types.h") ||
		!strings.Contains(out, "out/gen/android.hidl.base@1.0_genc++_headers/android/hidl/base/1.0/hwtypes.h") {
		t.Errorf("Expected hidl_cpp_headers outputs, got:\n%s", out)
	}

	// 4. Java interface jar deliverables
	if !strings.Contains(out, "build out/lib64/android.hidl.base-V1.0-java.jar: hidl_java transport/base/1.0/types.hal transport/base/1.0/IBase.hal") {
		t.Errorf("Expected hidl_java build edge for android.hidl.base-V1.0-java.jar, got:\n%s", out)
	}

	// 5. libhidlbase compiles the generated sources
	if !strings.Contains(out, "build out/obj/libhidlbase/android/hidl/base/1.0/BaseAll.o: cxx_compile out/gen/android.hidl.base@1.0_genc++/android/hidl/base/1.0/BaseAll.cpp") {
		t.Errorf("Expected libhidlbase to compile generated BaseAll.cpp, got:\n%s", out)
	}
	if !strings.Contains(out, "build out/obj/libhidlbase/android/hidl/base/1.0/types.o: cxx_compile out/gen/android.hidl.base@1.0_genc++/android/hidl/base/1.0/types.cpp") {
		t.Errorf("Expected libhidlbase to compile generated types.cpp, got:\n%s", out)
	}

	// 6. libhidlbase includes generated headers directory
	if !strings.Contains(out, "-Iout/gen/android.hidl.base@1.0_genc++_headers") {
		t.Errorf("Expected -Iout/gen/android.hidl.base@1.0_genc++_headers in includes, got:\n%s", out)
	}

	// 7. Java consumer links against android.hidl.base-V1.0-java.jar
	if !strings.Contains(out, "out/lib64/android.hidl.base-V1.0-java.jar") {
		t.Errorf("Expected java consumer to reference android.hidl.base-V1.0-java.jar, got:\n%s", out)
	}
}

func TestHidlInterfaceDependentJava(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	rootMod := &eval.EvaluatedModule{
		Type: "hidl_package_root",
		Name: "android.hidl",
		Properties: map[string]interface{}{
			"name": "android.hidl",
			"path": "transport",
		},
	}

	baseMod := &eval.EvaluatedModule{
		Type: "hidl_interface",
		Name: "android.hidl.base@1.0",
		Dir:  "transport/base/1.0",
		Properties: map[string]interface{}{
			"name":     "android.hidl.base@1.0",
			"root":     "android.hidl",
			"srcs":     []interface{}{"types.hal", "IBase.hal"},
			"gen_java": true,
		},
	}

	mgrMod := &eval.EvaluatedModule{
		Type: "hidl_interface",
		Name: "android.hidl.manager@1.0",
		Dir:  "transport/manager/1.0",
		Properties: map[string]interface{}{
			"name":       "android.hidl.manager@1.0",
			"root":       "android.hidl",
			"srcs":       []interface{}{"IServiceManager.hal"},
			"interfaces": []interface{}{"android.hidl.base@1.0"},
			"gen_java":   true,
		},
	}

	allocMod := &eval.EvaluatedModule{
		Type: "hidl_interface",
		Name: "android.hidl.allocator@1.0",
		Dir:  "transport/allocator/1.0",
		Properties: map[string]interface{}{
			"name":       "android.hidl.allocator@1.0",
			"root":       "android.hidl",
			"srcs":       []interface{}{"IAllocator.hal"},
			"interfaces": []interface{}{"android.hidl.base@1.0"},
			"gen_java":   false,
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{rootMod, baseMod, mgrMod, allocMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	out := buf.String()

	// manager-V1.0-java must have base-V1.0-java.jar as an implicit dependency
	if !strings.Contains(out, "build out/lib64/android.hidl.manager-V1.0-java.jar: hidl_java") ||
		!strings.Contains(out, "out/lib64/android.hidl.base-V1.0-java.jar") {
		t.Errorf("Expected manager Java edge to depend on base-V1.0-java.jar, got:\n%s", out)
	}

	// allocator has gen_java: false, so android.hidl.allocator-V1.0-java.jar must NOT exist
	if strings.Contains(out, "android.hidl.allocator-V1.0-java.jar") {
		t.Errorf("allocator@1.0 with gen_java: false must not emit java jar target")
	}
}

// TestStaticLibsLinkArchives verifies that static_libs entries resolve to an
// explicit archive (-l:libfoo.a) when Soong would link one, while unresolved
// entries keep their existing -l fallback.
func TestStaticLibsLinkArchives(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	bin := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "tool",
		Properties: map[string]interface{}{
			"name":        "tool",
			"srcs":        []interface{}{"main.cpp"},
			"static_libs": []interface{}{"libboth", "libonlystatic", "missing"},
		},
	}
	both := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libboth",
		Properties: map[string]interface{}{
			"name": "libboth",
			"srcs": []interface{}{"both.cpp"},
		},
	}
	staticOnly := &eval.EvaluatedModule{
		Type: "cc_library_static",
		Name: "libonlystatic",
		Properties: map[string]interface{}{
			"name": "libonlystatic",
			"srcs": []interface{}{"static.cpp"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{bin, both, staticOnly}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	content := buf.String()
	if !strings.Contains(content, "-l:libboth.a") {
		t.Errorf("expected ambiguous static_libs libboth to link as -l:libboth.a, got:\n%s", content)
	}
	if !strings.Contains(content, "-l:libonlystatic.a") {
		t.Errorf("expected static-only libonlystatic to link as -l:libonlystatic.a, got:\n%s", content)
	}
	if !strings.Contains(content, "-lmissing") {
		t.Errorf("expected unresolved static_libs missing to fall back to -lmissing, got:\n%s", content)
	}
}

func TestHostModuleIsolationFromTargetSysroot(t *testing.T) {
	opts := DefaultOptions(".", "out")
	opts.TargetArch = "x86_64"
	opts.TargetTriple = "x86_64-linux-android"
	opts.APILevel = 34
	opts.SysrootDir = "/apex/com.android.runtime.dev"
	opts.ClangPath = "clang"
	opts.ClangCxxPath = "clang++"

	var buf bytes.Buffer
	gen := New(opts, ninja.NewWriter(&buf), nil)

	targetBin := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "my_target_bin",
		Properties: map[string]interface{}{
			"name": "my_target_bin",
			"srcs": []interface{}{"target.cpp"},
		},
	}
	hostBin := &eval.EvaluatedModule{
		Type: "cc_binary_host",
		Name: "my_host_tool",
		Properties: map[string]interface{}{
			"name": "my_host_tool",
			"srcs": []interface{}{"host.cpp"},
			"shared_libs": []interface{}{"libprotobuf-cpp-full"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{targetBin, hostBin}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	content := buf.String()

	// Target binary should have --target and --sysroot
	targetIdx := strings.Index(content, "build out/bin/my_target_bin: link_binary")
	hostIdx := strings.Index(content, "build out/bin/my_host_tool: link_binary")
	if targetIdx == -1 || hostIdx == -1 {
		t.Fatalf("Expected both target and host binaries in ninja:\n%s", content)
	}

	targetSection := content[targetIdx:hostIdx]
	hostSection := content[hostIdx:]

	if !strings.Contains(targetSection, "--target=x86_64-linux-android34") {
		t.Errorf("expected target binary to contain --target=x86_64-linux-android34, got:\n%s", targetSection)
	}
	if !strings.Contains(targetSection, "--sysroot=/apex/com.android.runtime.dev") {
		t.Errorf("expected target binary to contain --sysroot=/apex/com.android.runtime.dev, got:\n%s", targetSection)
	}

	// Host binary must NOT contain target triple or target sysroot
	if strings.Contains(hostSection, "--target=x86_64-linux-android34") {
		t.Errorf("expected host binary NOT to contain --target=x86_64-linux-android34, got:\n%s", hostSection)
	}
	if strings.Contains(hostSection, "--sysroot=/apex/com.android.runtime.dev") {
		t.Errorf("expected host binary NOT to contain --sysroot=/apex/com.android.runtime.dev, got:\n%s", hostSection)
	}
	// Host binary should map protobuf-cpp-full to protobuf
	if !strings.Contains(hostSection, "-lprotobuf") {
		t.Errorf("expected host binary to link -lprotobuf, got:\n%s", hostSection)
	}
}

func TestAndroidAppImportWithPrefer(t *testing.T) {
	tempDir := t.TempDir()
	outDir := filepath.Join(tempDir, "out")

	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(tempDir, outDir)
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	// Prebuilt app with prefer: true
	prebuiltApp := &eval.EvaluatedModule{
		Type: "android_app_import",
		Name: "framework-res",
		Dir:  "prebuilts/target/framework-base",
		Properties: map[string]interface{}{
			"name":   "framework-res",
			"apk":    "framework-res.apk",
			"srcjar": "framework-res.srcjar",
			"prefer": true,
		},
	}

	// Source app of the same name (should be disabled by prefer)
	sourceApp := &eval.EvaluatedModule{
		Type: "android_app",
		Name: "framework-res",
		Dir:  "frameworks/base/core/res",
		Properties: map[string]interface{}{
			"name": "framework-res",
		},
	}

	// Consumer java library referencing framework-res{.aapt.srcjar}
	consumerLib := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "consumer_framework",
		Dir:  "frameworks/base",
		Properties: map[string]interface{}{
			"name": "consumer_framework",
			"srcs": []interface{}{":framework-res{.aapt.srcjar}", "Main.java"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{sourceApp, prebuiltApp, consumerLib}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	// 1. Verify prebuilt apk was copied
	expectedApk := filepath.Join(gen.binDir(), "framework-res.apk")
	if !strings.Contains(ninjaContent, expectedApk) {
		t.Errorf("Expected prebuilt apk %s in ninja:\n%s", expectedApk, ninjaContent)
	}

	// 2. Verify consumer library compiles against the prebuilt srcjar
	expectedSrcjar := filepath.Join("prebuilts/target/framework-base", "framework-res.srcjar")
	if !strings.Contains(ninjaContent, expectedSrcjar) {
		t.Errorf("Expected consumer library to reference %s in ninja:\n%s", expectedSrcjar, ninjaContent)
	}

	// 3. Verify sourceApp was disabled (no dummy /tmp/out/apps/framework-res/resources.apk)
	unwantedApk := filepath.Join(outDir, "apps", "framework-res", "resources.apk")
	if strings.Contains(ninjaContent, unwantedApk) {
		t.Errorf("Expected source app to be disabled, but found %s in ninja:\n%s", unwantedApk, ninjaContent)
	}
}

func TestJavaSdkLibraryImportAndAidlSrcs(t *testing.T) {
	tempDir := t.TempDir()
	outDir := filepath.Join(tempDir, "out")

	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(tempDir, outDir)
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	sdkLibImport := &eval.EvaluatedModule{
		Type: "java_sdk_library_import",
		Name: "art.module.public.api",
		Dir:  "prebuilts/target/art",
		Properties: map[string]interface{}{
			"name": "art.module.public.api",
			"public": map[string]interface{}{
				"jars": []interface{}{"share/art/art-public.jar"},
			},
			"module_lib": map[string]interface{}{
				"jars": []interface{}{"share/art/art-module-lib.jar"},
			},
		},
	}

	javaLibWithAidl := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "my-result-receiver",
		Dir:  "frameworks/libs",
		Properties: map[string]interface{}{
			"name":        "my-result-receiver",
			"sdk_version": "core_platform",
			"srcs": []interface{}{
				"IReceiver.aidl",
				"Receiver.java",
			},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{sdkLibImport, javaLibWithAidl}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	// 1. Verify java_sdk_library_import outputs
	moduleLibJar := filepath.Join(gen.libDir(), "art.module.public.api.stubs.module_lib.jar")
	if !strings.Contains(ninjaContent, moduleLibJar) {
		t.Errorf("Expected %s in ninja:\n%s", moduleLibJar, ninjaContent)
	}

	// 2. Verify aidl invocation in Java library build command
	if !strings.Contains(ninjaContent, "$aidl --lang=java") {
		t.Errorf("Expected $aidl in java compile rule:\n%s", ninjaContent)
	}
	if !strings.Contains(ninjaContent, "IReceiver.aidl") {
		t.Errorf("Expected IReceiver.aidl in ninja command:\n%s", ninjaContent)
	}
	if !strings.Contains(ninjaContent, "@"+filepath.Join(outDir, "classes", "my-result-receiver", "aidl.list")) {
		t.Errorf("Expected aidl.list argument to javac:\n%s", ninjaContent)
	}

	// 3. Verify core_platform sdk_version picks up art-module-lib.jar
	if !strings.Contains(ninjaContent, moduleLibJar) {
		t.Errorf("Expected classpath to contain %s:\n%s", moduleLibJar, ninjaContent)
	}
}

func TestSyspropLibraryJava(t *testing.T) {
	tempDir := t.TempDir()
	outDir := filepath.Join(tempDir, "out")
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(tempDir, outDir)
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	sysprop := &eval.EvaluatedModule{
		Type: "sysprop_library",
		Name: "PlatformProperties",
		Properties: map[string]interface{}{
			"name": "PlatformProperties",
			"srcs": []interface{}{"DisplayProperties.sysprop"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{sysprop}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	ninjaContent := buf.String()

	jarTarget := filepath.Join(gen.libDir(), "PlatformProperties.jar")
	if !strings.Contains(ninjaContent, jarTarget) {
		t.Errorf("Expected PlatformProperties.jar build edge:\n%s", ninjaContent)
	}
	if !strings.Contains(ninjaContent, "rule sysprop_library_java") {
		t.Errorf("Expected rule sysprop_library_java in ninja:\n%s", ninjaContent)
	}
}

func TestJavaLibraryProtoNanoCodegen(t *testing.T) {
	tempDir := t.TempDir()
	outDir := filepath.Join(tempDir, "out")
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(tempDir, outDir)
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	protoLib := &eval.EvaluatedModule{
		Type: "java_library_static",
		Name: "framework-protos",
		Properties: map[string]interface{}{
			"name": "framework-protos",
			"proto": map[string]interface{}{
				"type": "nano",
			},
			"srcs": []interface{}{"metrics_constants.proto"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{protoLib}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	ninjaContent := buf.String()

	if !strings.Contains(ninjaContent, "--plugin=protoc-gen-javanano=") {
		t.Errorf("Expected protoc-gen-javanano in command:\n%s", ninjaContent)
	}
	if !strings.Contains(ninjaContent, "--javanano_out=") {
		t.Errorf("Expected --javanano_out in command:\n%s", ninjaContent)
	}
	if !strings.Contains(ninjaContent, "@"+filepath.Join(outDir, "classes", "framework-protos", "proto.list")) {
		t.Errorf("Expected proto.list in javac args:\n%s", ninjaContent)
	}
}

func TestJavaAidlFrameworkAidlPreprocessed(t *testing.T) {
	tempDir := t.TempDir()
	outDir := filepath.Join(tempDir, "out")
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)

	// Create fake framework.aidl in sdk/34
	fakeSdkDir := filepath.Join(tempDir, "prebuilts/sdk/34/public")
	if err := os.MkdirAll(fakeSdkDir, 0755); err != nil {
		t.Fatal(err)
	}
	fakeFrameworkAidl := filepath.Join(fakeSdkDir, "framework.aidl")
	if err := os.WriteFile(fakeFrameworkAidl, []byte("// fake framework.aidl"), 0644); err != nil {
		t.Fatal(err)
	}

	opts := DefaultOptions(tempDir, outDir)
	opts.APILevel = 34
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "test-aidl-mod",
		Properties: map[string]interface{}{
			"name": "test-aidl-mod",
			"srcs": []interface{}{"ITest.aidl", "Test.java"},
		},
	}
	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	ninjaContent := buf.String()

	if !strings.Contains(ninjaContent, "-p"+fakeFrameworkAidl) {
		t.Errorf("Expected -p%s in ninja content, got:\n%s", fakeFrameworkAidl, ninjaContent)
	}
}

func TestCcLibraryAidlLibsAndCodegen(t *testing.T) {
	tempDir := t.TempDir()
	outDir := filepath.Join(tempDir, "out")
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)

	opts := DefaultOptions(tempDir, outDir)
	opts.APILevel = 34
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	aidlLib := &eval.EvaluatedModule{
		Type: "aidl_library",
		Name: "my_service_aidl",
		Dir:  "core/java",
		Properties: map[string]interface{}{
			"name": "my_service_aidl",
			"srcs": []interface{}{"com/example/IMyService.aidl"},
			"hdrs": []interface{}{"com/example/MyData.aidl"},
		},
	}

	ccMod := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "libmy_service",
		Dir:  "libs/myservice",
		Properties: map[string]interface{}{
			"name": "libmy_service",
			"srcs": []interface{}{"MyService.cpp"},
			"aidl": map[string]interface{}{
				"libs": []interface{}{"my_service_aidl"},
			},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{aidlLib, ccMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()

	// Verify aidl_cpp rule invocation with implicit header outputs
	expectedAidlOut := filepath.Join(outDir, "gen/libmy_service/aidl/com/example/IMyService.cpp")
	expectedAidlHdr := filepath.Join(outDir, "gen/libmy_service/aidl/com/example/IMyService.h")
	if !strings.Contains(ninjaContent, expectedAidlOut) {
		t.Errorf("Expected output %s in ninja content, got:\n%s", expectedAidlOut, ninjaContent)
	}
	if !strings.Contains(ninjaContent, expectedAidlHdr) {
		t.Errorf("Expected header %s in ninja content, got:\n%s", expectedAidlHdr, ninjaContent)
	}

	// Verify -Igen/libmy_service/aidl in compile command
	expectedInc := "-I" + filepath.Join(outDir, "gen/libmy_service/aidl")
	if !strings.Contains(ninjaContent, expectedInc) {
		t.Errorf("Expected include %s in ninja content, got:\n%s", expectedInc, ninjaContent)
	}

	// Verify LIBBINDER_EXPORTED definition
	if !strings.Contains(ninjaContent, "LIBBINDER_EXPORTED") {
		t.Errorf("Expected LIBBINDER_EXPORTED definition in ninja content, got:\n%s", ninjaContent)
	}
}

func TestMissingReferencedInputsPhonyUnderAllowMissingDeps(t *testing.T) {
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "out")
	srcDir := filepath.Join(tmpDir, "src")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}

	mainCpp := filepath.Join(srcDir, "main.cpp")
	if err := os.WriteFile(mainCpp, []byte("int main() { return 0; }\n"), 0644); err != nil {
		t.Fatal(err)
	}

	modules := []*eval.EvaluatedModule{
		{
			Name: "my_consumer",
			Type: "cc_library_shared",
			Dir:  "src",
			Properties: map[string]interface{}{
				"name":        "my_consumer",
				"srcs":        []interface{}{"main.cpp"},
				"static_libs": []interface{}{"nonexistent_aidl_interface-ndk"},
			},
		},
	}

	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(tmpDir, outDir)
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	if err := gen.Generate(modules); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	ninjaContent := buf.String()
	expectedMissingArchive := filepath.Join(outDir, "lib64/libnonexistent_aidl_interface-ndk.a")
	expectedPhonyLine := "build " + expectedMissingArchive + ": phony"
	if !strings.Contains(ninjaContent, expectedPhonyLine) {
		t.Errorf("Expected phony line %q in ninja output, got:\n%s", expectedPhonyLine, ninjaContent)
	}
}

func TestRootHeadersDoNotSuppressSubmodules(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	gen := New(opts, nw, nil)

	rootHdrMod := &eval.EvaluatedModule{
		Type: "cc_library_headers",
		Name: "libmedia_headers",
		Dir:  "",
		Properties: map[string]interface{}{
			"name":                "libmedia_headers",
			"export_include_dirs": []interface{}{"include"},
		},
	}

	childLibMod := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "libaudioutil",
		Dir:  "libaudioutil",
		Properties: map[string]interface{}{
			"name": "libaudioutil",
			"srcs": []interface{}{"util.cpp"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{rootHdrMod, childLibMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	hdrPhony := filepath.Join("out", "headers", "libmedia_headers")
	childLib := filepath.Join("out", "lib64", "libaudioutil.so")

	if strings.Contains(content, "default "+hdrPhony) {
		t.Errorf("Root cc_library_headers phony %s must not become default target:\n%s", hdrPhony, content)
	}
	if !strings.Contains(content, "default "+childLib) {
		t.Errorf("Expected child library %s to be included in default targets, got:\n%s", childLib, content)
	}
}

func TestAndroidAppUsesModuleScopedAndroidJar(t *testing.T) {
	tmpDir := t.TempDir()
	sdkDir := filepath.Join(tmpDir, "prebuilts", "sdk", "34", "system")
	pubDir := filepath.Join(tmpDir, "prebuilts", "sdk", "34", "public")
	for _, d := range []string{sdkDir, pubDir, filepath.Join(tmpDir, "app", "res", "values")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	sysJar := filepath.Join(sdkDir, "android.jar")
	pubJar := filepath.Join(pubDir, "android.jar")
	manifest := filepath.Join(tmpDir, "app", "AndroidManifest.xml")
	srcJava := filepath.Join(tmpDir, "app", "Main.java")
	if err := os.WriteFile(sysJar, []byte("sys"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pubJar, []byte("pub"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(`<manifest package="com.example.sys"/>`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcJava, []byte(`package com.example.sys; class Main {}`), 0644); err != nil {
		t.Fatal(err)
	}

	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(tmpDir, "out")
	opts.TopDir = tmpDir
	opts.APILevel = 34
	gen := New(opts, nw, nil)

	appMod := &eval.EvaluatedModule{
		Type: "android_app",
		Name: "SysPrivApp",
		Dir:  "app",
		Properties: map[string]interface{}{
			"name":        "SysPrivApp",
			"sdk_version": "system_current",
			"srcs":        []interface{}{"Main.java"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{appMod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, sysJar) {
		t.Errorf("Expected android_app with system_current to link against %s, got:\n%s", sysJar, content)
	}
}

func TestUserFlagsPrioritization(t *testing.T) {
	var buf strings.Builder
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.AllowMissingDeps = true
	opts.ExtraCflags = []string{"-Werror", "-fno-PIC", "-I/user/include"}
	opts.ExtraCppflags = []string{"-std=c++17"}
	opts.ExtraLdflags = []string{"-L/user/lib", "-Wl,-z,now"}
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "libtest_flags",
		Properties: map[string]interface{}{
			"name":               "libtest_flags",
			"srcs":               []interface{}{"foo.cpp", "bar.c"},
			"cflags":             []interface{}{"-O2"},
			"cpp_std":            "experimental",
			"local_include_dirs": []interface{}{"local_inc"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Verify user C++ flags (-std=c++17) appear AFTER auto-generated (-std=gnu++20)
	idxGnu20 := strings.Index(content, "-std=gnu++20")
	idxCpp17 := strings.Index(content, "-std=c++17")
	if idxGnu20 < 0 || idxCpp17 < 0 {
		t.Fatalf("Expected both -std=gnu++20 and -std=c++17 in output, got:\n%s", content)
	}
	if idxCpp17 < idxGnu20 {
		t.Errorf("User -std=c++17 (pos %d) should appear AFTER auto-generated -std=gnu++20 (pos %d)", idxCpp17, idxGnu20)
	}

	// 2. Verify user C flags (-Werror, -fno-PIC) appear AFTER auto-generated (-fPIC, -Wno-error=...)
	idxPic := strings.Index(content, "-fPIC")
	idxNoPic := strings.Index(content, "-fno-PIC")
	if idxPic < 0 || idxNoPic < 0 {
		t.Fatalf("Expected both -fPIC and -fno-PIC in output, got:\n%s", content)
	}
	if idxNoPic < idxPic {
		t.Errorf("User -fno-PIC (pos %d) should appear AFTER auto-generated -fPIC (pos %d)", idxNoPic, idxPic)
	}

	// 3. Verify user include (-I/user/include) appears BEFORE module includes (-Ilocal_inc)
	idxUserInc := strings.Index(content, "-I/user/include")
	idxModInc := strings.Index(content, "-Ilocal_inc")
	if idxUserInc < 0 || idxModInc < 0 {
		t.Fatalf("Expected both -I/user/include and -Ilocal_inc in output, got:\n%s", content)
	}
	if idxUserInc > idxModInc {
		t.Errorf("User include -I/user/include (pos %d) should appear BEFORE module include -Ilocal_inc (pos %d)", idxUserInc, idxModInc)
	}

	// 4. Verify user -L (/user/lib) appears BEFORE auto-generated -Lout/lib
	idxUserL := strings.Index(content, "-L/user/lib")
	idxOutL := strings.Index(content, "-Lout/lib")
	if idxUserL < 0 || idxOutL < 0 {
		t.Fatalf("Expected both -L/user/lib and -Lout/lib in output, got:\n%s", content)
	}
	if idxUserL > idxOutL {
		t.Errorf("User library dir -L/user/lib (pos %d) should appear BEFORE -Lout/lib (pos %d)", idxUserL, idxOutL)
	}

	// 5. Verify user linker option (-Wl,-z,now) appears AFTER auto-generated flags (e.g. -Wl,--pack-dyn-relocs)
	idxReloc := strings.Index(content, "--pack-dyn-relocs")
	idxZNow := strings.Index(content, "-Wl,-z,now")
	if idxReloc < 0 || idxZNow < 0 {
		t.Fatalf("Expected both --pack-dyn-relocs and -Wl,-z,now in output, got:\n%s", content)
	}
	if idxZNow < idxReloc {
		t.Errorf("User linker option -Wl,-z,now (pos %d) should appear AFTER auto-generated --pack-dyn-relocs (pos %d)", idxZNow, idxReloc)
	}
}

func TestVndkFlagsAndDiscovery(t *testing.T) {
	tmpDir := t.TempDir()
	// Create mock VNDK tree: tmpDir/v34/x86_64/include/test_hdr and tmpDir/v34/x86_64/arch-x86_64/shared
	vndkInc := filepath.Join(tmpDir, "v34", "x86_64", "include", "system", "core", "include")
	vndkLib := filepath.Join(tmpDir, "v34", "x86_64", "arch-x86_64", "shared", "vndk-core")
	if err := os.MkdirAll(vndkInc, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(vndkLib, 0755); err != nil {
		t.Fatal(err)
	}

	mod := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "libclient",
		Properties: map[string]interface{}{
			"name":         "libclient",
			"srcs":         []interface{}{"client.cpp"},
			"include_dirs": []interface{}{"/opt/android-sdk/vndk/v34/include"},
		},
	}

	// 1. By default (Vndk: false), VNDK includes are not injected
	var bufOff strings.Builder
	nwOff := ninja.NewWriter(&bufOff)
	optsOff := DefaultOptions(".", "out")
	optsOff.Vndk = false
	optsOff.TargetArch = "x86_64"
	optsOff.APILevel = 34
	genOff := New(optsOff, nwOff, nil)
	if err := genOff.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	outOff := bufOff.String()
	if strings.Contains(outOff, "vndk") {
		t.Errorf("Expected VNDK to be completely excluded when Vndk is false, got:\n%s", outOff)
	}

	// 2. When Vndk: true and VndkDir is set, auto-discovers <VndkDir>/v<api>/<arch>/include and shared lib paths
	var bufOn strings.Builder
	nwOn := ninja.NewWriter(&bufOn)
	optsOn := DefaultOptions(".", "out")
	optsOn.Vndk = true
	optsOn.VndkDir = tmpDir
	optsOn.TargetArch = "x86_64"
	optsOn.APILevel = 34
	genOn := New(optsOn, nwOn, nil)
	if err := genOn.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	outOn := bufOn.String()
	if !strings.Contains(outOn, vndkInc) {
		t.Errorf("Expected auto-discovered VNDK include dir %s in output, got:\n%s", vndkInc, outOn)
	}
	if !strings.Contains(outOn, "-L"+vndkLib) {
		t.Errorf("Expected auto-discovered VNDK lib dir -L%s in output, got:\n%s", vndkLib, outOn)
	}
}

func TestTestsDefaultOmittedAndSeparateEmission(t *testing.T) {
	prodMod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libproduction",
		Dir:  "",
		Properties: map[string]interface{}{
			"name": "libproduction",
			"srcs": []interface{}{"prod.cpp"},
		},
	}

	testMod := &eval.EvaluatedModule{
		Type: "cc_test",
		Name: "my_unit_test",
		Dir:  "",
		Properties: map[string]interface{}{
			"name":        "my_unit_test",
			"srcs":        []interface{}{"unit_test.cpp"},
			"shared_libs": []interface{}{"libproduction"},
		},
	}

	benchMod := &eval.EvaluatedModule{
		Type: "cc_benchmark",
		Name: "my_perf_bench",
		Dir:  "",
		Properties: map[string]interface{}{
			"name":        "my_perf_bench",
			"srcs":        []interface{}{"bench.cpp"},
			"shared_libs": []interface{}{"libproduction"},
		},
	}

	modules := []*eval.EvaluatedModule{prodMod, testMod, benchMod}

	// 1. By default (EnableTests: false), test & benchmark modules are completely omitted
	var mainBufDefault bytes.Buffer
	nwDefault := ninja.NewWriter(&mainBufDefault)
	optsDefault := DefaultOptions(".", "out")
	optsDefault.AllowMissingDeps = true
	genDefault := New(optsDefault, nwDefault, nil)

	if err := genDefault.Generate(modules); err != nil {
		t.Fatalf("Generate default failed: %v", err)
	}

	mainNinjaDefault := mainBufDefault.String()
	if !strings.Contains(mainNinjaDefault, "libproduction") {
		t.Errorf("Expected libproduction in default build.ninja")
	}
	if strings.Contains(mainNinjaDefault, "my_unit_test") {
		t.Errorf("Default build.ninja should not contain my_unit_test, got:\n%s", mainNinjaDefault)
	}
	if strings.Contains(mainNinjaDefault, "my_perf_bench") {
		t.Errorf("Default build.ninja should not contain my_perf_bench, got:\n%s", mainNinjaDefault)
	}

	// 2. When EnableTests: true with SetTestWriter, tests are emitted strictly to test.ninja
	var mainBuf bytes.Buffer
	var testBuf bytes.Buffer
	nwMain := ninja.NewWriter(&mainBuf)
	nwTest := ninja.NewWriter(&testBuf)

	optsTests := DefaultOptions(".", "out")
	optsTests.AllowMissingDeps = true
	optsTests.EnableTests = true
	optsTests.MainNinjaFile = "out/build.ninja"
	optsTests.TestOutFile = "out/test.ninja"

	genTests := New(optsTests, nwMain, nil)
	genTests.SetTestWriter(nwTest)

	if err := genTests.Generate(modules); err != nil {
		t.Fatalf("Generate with tests failed: %v", err)
	}

	mainNinja := mainBuf.String()
	testNinja := testBuf.String()

	// build.ninja must only contain production targets
	if !strings.Contains(mainNinja, "libproduction") {
		t.Errorf("Expected libproduction in build.ninja")
	}
	if strings.Contains(mainNinja, "my_unit_test") {
		t.Errorf("build.ninja should not contain my_unit_test when tests are enabled, got:\n%s", mainNinja)
	}
	if strings.Contains(mainNinja, "my_perf_bench") {
		t.Errorf("build.ninja should not contain my_perf_bench when tests are enabled, got:\n%s", mainNinja)
	}

	// test.ninja must include build.ninja, contain test rules, and set default
	if !strings.Contains(testNinja, "include build.ninja") {
		t.Errorf("Expected test.ninja to contain 'include build.ninja', got:\n%s", testNinja)
	}
	if !strings.Contains(testNinja, "out/tests/my_unit_test") {
		t.Errorf("Expected test.ninja to define out/tests/my_unit_test, got:\n%s", testNinja)
	}
	if !strings.Contains(testNinja, "out/tests/my_perf_bench") {
		t.Errorf("Expected test.ninja to define out/tests/my_perf_bench, got:\n%s", testNinja)
	}
	if !strings.Contains(testNinja, "default out/tests/my_unit_test out/tests/my_perf_bench") &&
		!strings.Contains(testNinja, "default out/tests/my_perf_bench out/tests/my_unit_test") {
		t.Errorf("Expected test.ninja to set default to test targets, got:\n%s", testNinja)
	}
}

func TestPreprocessRuleEmissionWithE(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	modCpp := &eval.EvaluatedModule{
		Type: "cc_object",
		Name: "libseccomp_gen_syscall_nrs_x86",
		Properties: map[string]interface{}{
			"name":   "libseccomp_gen_syscall_nrs_x86",
			"srcs":   []interface{}{"seccomp/gen_syscall_nrs_x86.cpp"},
			"cflags": []interface{}{"-dD", "-E", "-Wall", "-Werror", "-nostdinc"},
		},
	}
	modC := &eval.EvaluatedModule{
		Type: "cc_object",
		Name: "gen_c_preprocess",
		Properties: map[string]interface{}{
			"name":   "gen_c_preprocess",
			"srcs":   []interface{}{"seccomp/gen_syscall_nrs.c"},
			"cflags": []interface{}{"-dD", "-E", "-Wall", "-Werror"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{modCpp, modC}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	// Check rule definitions
	if !strings.Contains(content, "rule cxx_preprocess") {
		t.Errorf("Expected rule cxx_preprocess in ninja output")
	}
	if !strings.Contains(content, "command = $cxx -MD -MF $out.d $cflags $includes -o $out $in") {
		t.Errorf("Expected cxx_preprocess rule without -c, got:\n%s", content)
	}
	if !strings.Contains(content, "rule cc_preprocess") {
		t.Errorf("Expected rule cc_preprocess in ninja output")
	}
	if !strings.Contains(content, "command = $cc -MD -MF $out.d $cflags $includes -o $out $in") {
		t.Errorf("Expected cc_preprocess rule without -c, got:\n%s", content)
	}

	// Check build edges
	if !strings.Contains(content, ": cxx_preprocess seccomp/gen_syscall_nrs_x86.cpp") {
		t.Errorf("Expected cxx_preprocess build edge for libseccomp_gen_syscall_nrs_x86, got:\n%s", content)
	}
	if !strings.Contains(content, ": cc_preprocess seccomp/gen_syscall_nrs.c") {
		t.Errorf("Expected cc_preprocess build edge for gen_c_preprocess, got:\n%s", content)
	}
}

func TestCliIncludePrecedenceOverAmbientApex(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	// Simulate makeapex ambient CFLAGS/CXXFLAGS
	opts.EnvCflags = []string{"-I/apex/com.android.bionic.libc.dev/include", "-I/apex/include"}
	opts.EnvCppflags = []string{"-I/apex/com.android.bionic.libc.dev/include", "-I/apex/include"}
	// User explicit CLI flags
	opts.CliCflags = []string{"-Ilibc/include"}
	opts.CliCppflags = []string{"-I/opt/custom/cxx_inc"}

	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library_shared",
		Name: "libmytest",
		Properties: map[string]interface{}{
			"name":               "libmytest",
			"srcs":               []interface{}{"main.cpp", "helper.c"},
			"local_include_dirs": []interface{}{"local/inc"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// Find the C++ compilation edge
	cppIdx := strings.Index(content, "build out/obj/libmytest/main.o: cxx_compile")
	if cppIdx == -1 {
		t.Fatalf("Expected cxx_compile edge for main.cpp")
	}
	cIdx := strings.Index(content, "build out/obj/libmytest/helper.o: cc_compile")
	if cIdx == -1 {
		t.Fatalf("Expected cc_compile edge for helper.c")
	}

	cppSection := content[cppIdx:cIdx]
	// In C++ edge:
	// 1. -I/opt/custom/cxx_inc (from CliCppflags) MUST be before -Ilibc/include (from CliCflags)
	// 2. Both MUST be before local/inc and before ambient /apex/
	cxxIncPos := strings.Index(cppSection, "-I/opt/custom/cxx_inc")
	cIncPos := strings.Index(cppSection, "-Ilibc/include")
	apexIncPos := strings.Index(cppSection, "-I/apex/com.android.bionic.libc.dev/include")

	if cxxIncPos == -1 {
		t.Errorf("Expected -I/opt/custom/cxx_inc in C++ includes, got:\n%s", cppSection)
	}
	if cIncPos == -1 {
		t.Errorf("Expected -Ilibc/include in C++ includes, got:\n%s", cppSection)
	}
	if apexIncPos == -1 {
		t.Errorf("Expected -I/apex/com.android.bionic.libc.dev/include in C++ includes, got:\n%s", cppSection)
	}

	if cxxIncPos > cIncPos {
		t.Errorf("Expected CliCppflags (-I/opt/custom/cxx_inc) before CliCflags (-Ilibc/include) for C++ TU")
	}
	if cIncPos > apexIncPos {
		t.Errorf("Expected CLI flags before ambient /apex/ includes for C++ TU")
	}
}

func TestCcObjectSingleOutputAndGenruleInputs(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	// 1. Non-CRT cc_object (e.g. libseccomp_gen_syscall_nrs_x86)
	modObj := &eval.EvaluatedModule{
		Type: "cc_object",
		Name: "libseccomp_gen_syscall_nrs_x86",
		Properties: map[string]interface{}{
			"name":   "libseccomp_gen_syscall_nrs_x86",
			"srcs":   []interface{}{"seccomp/gen_syscall_nrs_x86.cpp"},
			"cflags": []interface{}{"-dD", "-E"},
		},
	}

	// 2. Genrule consuming the cc_object via srcs
	modGen := &eval.EvaluatedModule{
		Type: "genrule",
		Name: "libseccomp_policy_x86",
		Properties: map[string]interface{}{
			"name": "libseccomp_policy_x86",
			"srcs": []interface{}{
				"SYSCALLS.TXT",
				":libseccomp_gen_syscall_nrs_x86",
			},
			"out": []interface{}{"x86_policy.cpp"},
			"cmd": "genseccomp --out-dir=$(genDir) $(in)",
		},
	}

	// 3. CRT cc_object (e.g. crtbegin_so)
	modCrt := &eval.EvaluatedModule{
		Type: "cc_object",
		Name: "crtbegin_so",
		Properties: map[string]interface{}{
			"name": "crtbegin_so",
			"srcs": []interface{}{"crtbegin.c"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{modObj, modGen, modCrt}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// Verify libseccomp_gen_syscall_nrs_x86 is NOT copied to lib64
	if strings.Contains(content, "out/lib64/libseccomp_gen_syscall_nrs_x86.o") {
		t.Errorf("Did not expect non-CRT object to be copied to out/lib64/libseccomp_gen_syscall_nrs_x86.o, got:\n%s", content)
	}

	// Verify genrule receives exactly ONE input for :libseccomp_gen_syscall_nrs_x86
	expectedObj := filepath.Join("out", "obj", "libseccomp_gen_syscall_nrs_x86", "libseccomp_gen_syscall_nrs_x86.o")
	expectedEdge := "build out/gen/libseccomp_policy_x86/x86_policy.cpp: genrule_cmd SYSCALLS.TXT " + expectedObj + "\n"
	if !strings.Contains(content, expectedEdge) {
		t.Errorf("Expected genrule edge %q in ninja file, got:\n%s", expectedEdge, content)
	}

	// Verify crtbegin_so is copied to lib64
	expectedCrt := filepath.Join("out", "lib64", "crtbegin_so.o")
	if !strings.Contains(content, "build "+expectedCrt+": copy") {
		t.Errorf("Expected CRT object to be copied to %s, got:\n%s", expectedCrt, content)
	}
}

func TestJavacFlagsAndExtraJavacflags(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.ExtraJavacflags = []string{"--add-exports=java.base/sun.security.x509=ALL-UNNAMED"}
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "java_library",
		Name: "conscrypt_test",
		Properties: map[string]interface{}{
			"name":       "conscrypt_test",
			"srcs":       []interface{}{"A.java"},
			"javacflags": []interface{}{"-Xlint:all"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "-Xlint:all --add-exports=java.base/sun.security.x509=ALL-UNNAMED") {
		t.Errorf("Expected javacflags in javac_compile command, got:\n%s", content)
	}
}

func TestIdirafterPrecedence(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.CliCflags = []string{"-I/tier0/include", "-idirafter", "/apex/include"}
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libfoo",
		Properties: map[string]interface{}{
			"name": "libfoo",
			"srcs": []interface{}{"foo.c"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "-idirafter /apex/include") {
		t.Errorf("Expected -idirafter /apex/include in includes, got:\n%s", content)
	}
	idxTier0 := strings.Index(content, "-I/tier0/include")
	idxIdir := strings.Index(content, "-idirafter /apex/include")
	if idxTier0 == -1 || idxIdir == -1 || idxTier0 > idxIdir {
		t.Errorf("Expected -I/tier0/include before -idirafter /apex/include, got:\n%s", content)
	}
}

func TestProtobufNdkAlias(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_library",
		Name: "libbar",
		Properties: map[string]interface{}{
			"name":        "libbar",
			"srcs":        []interface{}{"bar.c"},
			"shared_libs": []interface{}{"libprotobuf-cpp-lite-ndk"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()
	if !strings.Contains(content, "-lprotobuf-lite") {
		t.Errorf("Expected -lprotobuf-lite for libprotobuf-cpp-lite-ndk, got:\n%s", content)
	}
}

func TestExplicitUserFlagsPriority(t *testing.T) {
	var buf bytes.Buffer
	nw := ninja.NewWriter(&buf)
	opts := DefaultOptions(".", "out")
	opts.CliCflags = []string{"-I/user/c_inc", "-O0", "-DUSER_MACRO=1"}
	opts.CliCppflags = []string{"-I/user/cxx_inc", "-Wno-error", "-std=c++20"}
	opts.CliLdflags = []string{"-L/user/lib", "-Wl,-rpath,/user/lib", "-Wl,-z,now"}
	gen := New(opts, nw, nil)

	mod := &eval.EvaluatedModule{
		Type: "cc_binary",
		Name: "priority_bin",
		Properties: map[string]interface{}{
			"name":     "priority_bin",
			"srcs":     []interface{}{"main.cpp"},
			"cflags":   []interface{}{"-O2", "-DUSER_MACRO=0", "-I/bp/inc"},
			"cppflags": []interface{}{"-Werror", "-std=c++17"},
			"ldflags":  []interface{}{"-L/bp/lib", "-Wl,-z,lazy"},
		},
	}

	if err := gen.Generate([]*eval.EvaluatedModule{mod}); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	content := buf.String()

	// 1. Verify include precedence: /user/cxx_inc and /user/c_inc before /bp/inc
	idxUserCxxInc := strings.Index(content, "-I/user/cxx_inc")
	idxUserCInc := strings.Index(content, "-I/user/c_inc")
	idxBpInc := strings.Index(content, "-I/bp/inc")
	if idxUserCxxInc == -1 || idxUserCInc == -1 || idxBpInc == -1 {
		t.Fatalf("Expected include dirs in generated ninja output, got:\n%s", content)
	}
	if idxUserCxxInc > idxBpInc || idxUserCInc > idxBpInc {
		t.Errorf("User includes must precede blueprint includes: userCxx=%d, userC=%d, bp=%d", idxUserCxxInc, idxUserCInc, idxBpInc)
	}

	// 2. Verify compilation flag precedence: user flags placed at the end so they override blueprint flags
	idxO2 := strings.Index(content, "-O2")
	idxO0 := strings.Index(content, "-O0")
	if idxO2 == -1 || idxO0 == -1 || idxO0 < idxO2 {
		t.Errorf("Expected user -O0 to follow blueprint -O2 for command-line override: O2=%d, O0=%d", idxO2, idxO0)
	}

	idxMacro0 := strings.Index(content, "-DUSER_MACRO=0")
	idxMacro1 := strings.Index(content, "-DUSER_MACRO=1")
	if idxMacro0 == -1 || idxMacro1 == -1 || idxMacro1 < idxMacro0 {
		t.Errorf("Expected user -DUSER_MACRO=1 to follow blueprint -DUSER_MACRO=0: m0=%d, m1=%d", idxMacro0, idxMacro1)
	}

	idxWerror := strings.Index(content, "-Werror")
	idxWnoError := strings.Index(content, "-Wno-error")
	if idxWerror == -1 || idxWnoError == -1 || idxWnoError < idxWerror {
		t.Errorf("Expected user -Wno-error to follow blueprint -Werror: Werror=%d, WnoError=%d", idxWerror, idxWnoError)
	}

	idxCpp17 := strings.Index(content, "-std=c++17")
	idxCpp20 := strings.Index(content, "-std=c++20")
	if idxCpp17 == -1 || idxCpp20 == -1 || idxCpp20 < idxCpp17 {
		t.Errorf("Expected user -std=c++20 to follow blueprint -std=c++17: cpp17=%d, cpp20=%d", idxCpp17, idxCpp20)
	}

	// 3. Verify linker flag precedence:
	// -L search paths: user -L/user/lib must precede blueprint -L/bp/lib and generated -Lout/lib64
	idxUserLib := strings.Index(content, "-L/user/lib")
	idxBpLib := strings.Index(content, "-L/bp/lib")
	idxOutLib := strings.Index(content, "-Lout/lib64")
	if idxUserLib == -1 || idxBpLib == -1 || idxOutLib == -1 {
		t.Fatalf("Expected linker -L dirs in generated output, got:\n%s", content)
	}
	if idxUserLib > idxBpLib || idxUserLib > idxOutLib {
		t.Errorf("User -L/user/lib must precede -L/bp/lib and -Lout/lib64: user=%d, bp=%d, out=%d", idxUserLib, idxBpLib, idxOutLib)
	}

	// Linker general flags: user options (-Wl,-z,now, -Wl,-rpath,/user/lib) must follow blueprint options (-Wl,-z,lazy)
	idxZlazy := strings.Index(content, "-Wl,-z,lazy")
	idxZnow := strings.Index(content, "-Wl,-z,now")
	if idxZlazy == -1 || idxZnow == -1 || idxZnow < idxZlazy {
		t.Errorf("Expected user -Wl,-z,now to follow blueprint -Wl,-z,lazy: zlazy=%d, znow=%d", idxZlazy, idxZnow)
	}
	if !strings.Contains(content, "-Wl,-rpath,/user/lib") {
		t.Errorf("Expected user -Wl,-rpath,/user/lib in linker output, got:\n%s", content)
	}
}




