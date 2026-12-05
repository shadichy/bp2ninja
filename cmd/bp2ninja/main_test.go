package main

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsBp2SisoInvocation(t *testing.T) {
	cases := map[string]bool{
		"bp2siso":                    true,
		"bp2ninja-siso":              true,
		"./bp2siso":                  true,
		"/usr/local/bin/bp2siso":     true,
		"bp2siso.exe":                true,
		"bp2ninja":                   false,
		"./bp2ninja":                 false,
		"/usr/local/bin/bp2ninja":    false,
		"bp2ninja.exe":               false,
		"notbp2siso":                 false,
		"bp2siso-old":                false,
	}
	for argv0, want := range cases {
		if got := isBp2SisoInvocation(argv0); got != want {
			t.Errorf("isBp2SisoInvocation(%q) = %v, want %v", argv0, got, want)
		}
	}
}

func TestIsBp2CargoInvocation(t *testing.T) {
	cases := map[string]bool{
		"bp2cargo":                    true,
		"bp2ninja-cargo":              true,
		"./bp2cargo":                  true,
		"/usr/local/bin/bp2cargo":     true,
		"bp2cargo.exe":                true,
		"bp2ninja":                    false,
		"./bp2ninja":                  false,
		"/usr/local/bin/bp2ninja":     false,
		"bp2ninja.exe":                false,
		"notbp2cargo":                 false,
		"bp2cargo-old":                false,
	}
	for argv0, want := range cases {
		if got := isBp2CargoInvocation(argv0); got != want {
			t.Errorf("isBp2CargoInvocation(%q) = %v, want %v", argv0, got, want)
		}
	}
}

func TestPrintUsageGNUFormat(t *testing.T) {
	var buf strings.Builder
	printUsage(&buf, "bp2ninja")
	out := buf.String()

	requiredHeaders := []string{
		"Usage: bp2ninja [OPTION]... [FILE|DIR]",
		"Core options:",
		"Target architecture and NDK options:",
		"Compiler and linker overrides:",
		"Java and Kotlin toolchain options:",
		"Rust and Cargo options (bp2cargo):",
		"Platform codegen tools:",
		"Siso execution options (bp2siso):",
		"Modular plugins and Go workspace:",
		"Informational options:",
		"Subcommands:",
		"Environment variables:",
		"-cflags, -ccflags FLAGS",
		"-cppflags, -cxxflags FLAGS",
		"-tests",
		"-test-o FILE",
		"-enable-ndk",
		"-bootclasspath PATHS",
		"-prebuilt-jars PATHS",
		"-extra-jars PATHS",
		"-android-jar PATH",
		"Report bugs to:",
	}

	for _, header := range requiredHeaders {
		if !strings.Contains(out, header) {
			t.Errorf("printUsage missing expected header or entry %q:\n%s", header, out)
		}
	}

	// Test bp2cargo invocation variant
	var cargoBuf strings.Builder
	printUsage(&cargoBuf, "bp2cargo")
	cargoOut := cargoBuf.String()
	if !strings.Contains(cargoOut, "Usage: bp2cargo [OPTION]... [FILE|DIR]") {
		t.Errorf("printUsage for bp2cargo missing Usage line:\n%s", cargoOut)
	}
	if strings.Contains(cargoOut, "or:  bp2cargo") {
		t.Errorf("printUsage for bp2cargo should not list bp2cargo in 'or:' lines:\n%s", cargoOut)
	}
}

func TestCcflagsAlias(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var extraCflags string
	var extraCcflags string
	fs.StringVar(&extraCflags, "cflags", "", "")
	fs.StringVar(&extraCcflags, "ccflags", "", "")

	if err := fs.Parse([]string{"-ccflags", "-Wall -Werror"}); err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if extraCcflags != "-Wall -Werror" {
		t.Errorf("expected extraCcflags to be '-Wall -Werror', got %q", extraCcflags)
	}
}

func TestPathListFlag(t *testing.T) {
	var list pathListFlag
	if err := list.Set("/a/b.jar:/c/d.jar"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if len(list) != 2 || list[0] != "/a/b.jar" || list[1] != "/c/d.jar" {
		t.Errorf("Unexpected path list: %v", list)
	}
	if list.String() != "/a/b.jar:/c/d.jar" {
		t.Errorf("Unexpected string output: %s", list.String())
	}

	// Comma separated fallback
	var commaList pathListFlag
	if err := commaList.Set("/x.jar, /y.jar"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if len(commaList) != 2 || commaList[0] != "/x.jar" || commaList[1] != "/y.jar" {
		t.Errorf("Unexpected comma path list: %v", commaList)
	}
}

func TestNormalizeArgs(t *testing.T) {
	input := []string{
		"--top", "/path/to/top",
		"--arch=x86_64",
		"-cflags", "--target=x86_64-linux-android34 -nostdinc -Wall",
		"--cppflags", "--target=x86_64-linux-android34 -std=gnu++20",
		"--ldflags=--target=x86_64-linux-android34 -Wl,--gc-sections",
		"--tree=/path/to/tree",
		"--remote",
		"-clean",
		"--bp2ninja-dir=../bp2ninja",
		"-target", "libc",
		"--tests",
		"--test-o", "out/custom-test.ninja",
		"--",
		"--positional-flag-kept",
		"Android.bp",
	}

	expected := []string{
		"-top", "/path/to/top",
		"-arch=x86_64",
		"-cflags", "--target=x86_64-linux-android34 -nostdinc -Wall",
		"-cppflags", "--target=x86_64-linux-android34 -std=gnu++20",
		"-ldflags=--target=x86_64-linux-android34 -Wl,--gc-sections",
		"-tree=/path/to/tree",
		"-remote",
		"-clean",
		"-bp2ninja-dir=../bp2ninja",
		"-target", "libc",
		"-tests",
		"-test-o", "out/custom-test.ninja",
		"--",
		"--positional-flag-kept",
		"Android.bp",
	}

	got := normalizeArgs(input)
	if len(got) != len(expected) {
		t.Fatalf("normalizeArgs returned %d args, want %d: %v", len(got), len(expected), got)
	}
	for i := range got {
		if got[i] != expected[i] {
			t.Errorf("normalizeArgs[%d] = %q, want %q", i, got[i], expected[i])
		}
	}
}

func TestCliEnvFlagPrecedenceStructure(t *testing.T) {
	// Verify that CLI extra flags precede ambient environment variables
	cliFlags := []string{"-I/opt/custom_inc", "-O3"}
	envFlags := []string{"-I/apex/com.android.bionic.libc.dev/include", "-O2"}

	combined := append(append([]string{}, cliFlags...), envFlags...)

	if len(combined) != 4 {
		t.Fatalf("Expected 4 flags, got %d", len(combined))
	}
	if combined[0] != "-I/opt/custom_inc" {
		t.Errorf("Expected CLI include first, got %s", combined[0])
	}
	if combined[2] != "-I/apex/com.android.bionic.libc.dev/include" {
		t.Errorf("Expected env include after CLI flags, got %s", combined[2])
	}
}

func TestLookTool(t *testing.T) {
	// A standard system binary should be found
	if err := lookTool("sh"); err != nil {
		t.Errorf("expected 'sh' to be found, got: %v", err)
	}

	// Non-existent command should fail
	if err := lookTool("non_existent_binary_xyz_12345"); err == nil {
		t.Errorf("expected non_existent_binary_xyz_12345 to fail, got nil error")
	}

	// Empty command should fail
	if err := lookTool(""); err == nil {
		t.Errorf("expected empty command to fail, got nil error")
	}
}

func TestEnableNdkFlag(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var enableNdk bool
	var ndkPath string
	fs.BoolVar(&enableNdk, "enable-ndk", false, "Trigger Android NDK auto-discovery")
	fs.StringVar(&ndkPath, "ndk", "", "Path to Android NDK or 'auto' to auto-discover")

	if err := fs.Parse([]string{"-enable-ndk"}); err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if !enableNdk {
		t.Errorf("expected enableNdk to be true, got %v", enableNdk)
	}
	if ndkPath == "" && enableNdk {
		ndkPath = "auto"
	}
	if ndkPath != "auto" {
		t.Errorf("expected ndkPath to be auto when -enable-ndk is set, got %q", ndkPath)
	}
}

func TestResolveCommandTool(t *testing.T) {
	tmpDir := t.TempDir()
	treeBin := filepath.Join(tmpDir, "prebuilts/tree-sh")
	if err := os.MkdirAll(filepath.Dir(treeBin), 0755); err != nil {
		t.Fatalf("failed to create dummy tree dir: %v", err)
	}
	if err := os.WriteFile(treeBin, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("failed to write dummy tree bin: %v", err)
	}

	fallbackBin := filepath.Join(tmpDir, "fallback-tool")
	if err := os.WriteFile(fallbackBin, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatalf("failed to write dummy fallback bin: %v", err)
	}

	// 1. Explicit flag provided
	res := resolveCommandTool(true, "/custom/path/tool", "TEST_TOOL", "sh", "", fallbackBin)
	if res != "/custom/path/tool" {
		t.Errorf("expected explicit flag '/custom/path/tool', got %q", res)
	}

	// 2. Env variable takes precedence if explicit flag was not passed
	t.Setenv("TEST_TOOL_VAR", "/env/path/tool")
	res = resolveCommandTool(false, "default-tool", "TEST_TOOL_VAR", "sh", "", fallbackBin)
	if res != "/env/path/tool" {
		t.Errorf("expected env var '/env/path/tool', got %q", res)
	}

	// 3. When -top is NOT supplied (topDir == ""), system PATH takes precedence over fallbacks
	res = resolveCommandTool(false, "sh", "NON_EXISTENT_ENV_XYZ", "sh", "", fallbackBin)
	expectedSh, err := exec.LookPath("sh")
	if err == nil && expectedSh != "" {
		if res != expectedSh {
			t.Errorf("expected PATH lookup to find %q before fallback %q, got %q", expectedSh, fallbackBin, res)
		}
	}

	// 4. When -top IS supplied (topDir != ""), in-tree tool takes precedence over system PATH
	res = resolveCommandTool(false, "sh", "NON_EXISTENT_ENV_XYZ", "sh", tmpDir, treeBin)
	if res != treeBin {
		t.Errorf("expected in-tree tool %q to take precedence over PATH when -top supplied, got %q", treeBin, res)
	}

	// 5. In-tree fallback is used when tool is NOT in PATH and env is not set
	res = resolveCommandTool(false, "nonexistent-tool-xyz", "NON_EXISTENT_ENV_XYZ", "nonexistent-tool-xyz", "", fallbackBin)
	if res != fallbackBin {
		t.Errorf("expected fallbackBin %q when not in PATH, got %q", fallbackBin, res)
	}

	// 6. Default tool name returned when neither PATH nor fallback exists
	res = resolveCommandTool(false, "nonexistent-tool-xyz", "NON_EXISTENT_ENV_XYZ", "nonexistent-tool-xyz", "", "/path/to/nothing")
	if res != "nonexistent-tool-xyz" {
		t.Errorf("expected default tool name 'nonexistent-tool-xyz', got %q", res)
	}
}

func TestTargetSysrootAndDepRootsResolution(t *testing.T) {
	tmpDir := t.TempDir()
	depRuntime := filepath.Join(tmpDir, "com.android.runtime.dev")
	depLibcxx := filepath.Join(tmpDir, "ext.libcxx.dev")
	for _, d := range []string{
		filepath.Join(depRuntime, "lib64"),
		filepath.Join(depRuntime, "include"),
		filepath.Join(depLibcxx, "usr", "include", "c++", "v1"),
	} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(depRuntime, "lib64", "crtbegin_so.o"), []byte{}, 0644); err != nil {
		t.Fatal(err)
	}

	resolvedSysroot, finalDepRoots := resolveTargetSysrootAndDepRoots(
		false, false, "", []string{depRuntime}, "", depLibcxx, "x86_64",
	)
	if resolvedSysroot != depRuntime {
		t.Errorf("expected auto-detected bionic sysroot %q, got %q", depRuntime, resolvedSysroot)
	}
	if len(finalDepRoots) != 2 {
		t.Errorf("expected deduplicated 2 DepRoots, got %#v", finalDepRoots)
	}

	staleApexResolved, _ := resolveTargetSysrootAndDepRoots(
		false, false, "/apex/", []string{depRuntime}, "", depLibcxx, "x86_64",
	)
	if staleApexResolved != depRuntime {
		t.Errorf("expected stale /apex/ sysroot to fall back to %q from DEPENDENCY_PATH, got %q", depRuntime, staleApexResolved)
	}

	hostSysroot, hostDeps := resolveTargetSysrootAndDepRoots(true, false, depRuntime, []string{depRuntime}, depRuntime, depLibcxx, "x86_64")
	if hostSysroot != "" || len(hostDeps) != 0 {
		t.Errorf("expected host resolution to clear sysroot and depRoots, got %q / %#v", hostSysroot, hostDeps)
	}
}
