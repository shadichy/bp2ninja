package generator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"bp2ninja/pkg/eval"
	"bp2ninja/pkg/ndk"
	"bp2ninja/pkg/ninja"
	"bp2ninja/pkg/plugins"
)

// Options specifies configuration for Ninja generation.
type Options struct {
	TopDir string
	OutDir string
	// Prefix is the runtime install prefix: link edges gain rpath flags for
	// <prefix>/<libsub> (and a deploy-relative $$ORIGIN form) so linked
	// artifacts find their shared libraries — and libc — once deployed
	// (/system, /apex/<name>...). Build outputs always stay in the build-local
	// out/ layout and the link-time -L search is unchanged. "", "." and "/"
	// select relative mode (no rpath flags).
	Prefix              string
	SysrootDir          string
	PrebuiltLibDir      string
	ClangPath           string
	ClangCxxPath        string
	ArPath              string
	Aapt2Path           string
	AndroidJarPath      string
	KotlincPath         string
	JavacPath           string
	JarPath             string
	TurbinePath         string
	HidlGenPath         string
	TargetArch          string
	TargetTriple        string
	APILevel            int
	NDKDir              string
	EnableNDK           bool
	AllowMissingDeps    bool
	BpDir               string
	ExtraCflags         []string
	ExtraCppflags       []string
	ExtraLdflags        []string
	ExtraAsflags        []string
	CliCflags           []string
	CliCppflags         []string
	CliLdflags          []string
	CliAsflags          []string
	EnvCflags           []string
	EnvCppflags         []string
	EnvLdflags          []string
	EnvAsflags          []string
	LdPath              string
	StripPath           string
	ObjcopyPath         string
	IncludeRoot         string
	IsHost              bool
	HostCodegenArches   []string
	TargetCodegenArches []string

	// Host tools and code generators
	XsdcPath             string // xsdc CLI binary path
	ConvLinkerConfigPath string // conv_linker_config CLI binary path
	XmllintPath          string // xmllint CLI binary path
	MkbootimgPath        string // mkbootimg CLI binary path
	AvbtoolPath          string // avbtool CLI binary path
	LpmakePath           string // lpmake CLI binary path
	CompatConfigPath     string // process-compat-config CLI binary path
	AidlPath             string // aidl CLI binary path
	MetalavaPath         string // metalava CLI binary path

	// Rust and Cargo options
	Cargo        bool   // Whether to synthesize Cargo.toml manifests and drive build via cargo
	CargoPath    string // cargo CLI binary path
	CargoOutDir  string // Custom output directory for Cargo manifests
	CargoOffline bool   // Pass --offline and CARGO_NET_OFFLINE=true to cargo
	BindgenPath  string // bindgen CLI binary path

	// Platform sysroot and ABI controls
	SkipAbiLevel    int      // Skip base ABI libraries at or below this level
	DisableSkipAbis bool     // Disable skipping base ABI libraries (force APEX resolution)
	DepRoots        []string // External dependency mount / sysroot roots (e.g. from DEPENDENCY_PATH / extra -bp)
	JavaEncoding    string   // Default Java source encoding (default: UTF-8)
	JavaVersion     string   // Target Java language/bytecode version (e.g. "8", "11", "17")
	ExtraJavacflags []string // Extra flags passed to javac compilation (or via $JAVACFLAGS)

	// VNDK options
	Vndk         bool   // Enable VNDK snapshot headers and discovery (default: false)
	HonorStl     bool   // Honour `stl: "none"` at link time (default: false)
	HonorSysLibs bool   // Honour an explicitly empty system_shared_libs with -nostdlib (default: false)
	VndkDir      string // Base directory containing VNDK snapshots (<path>/v<api level>)

	// Module filtering
	Targets        []string // If non-empty, only generate these module names (positive filter)
	ExcludeTargets []string // Module names to skip during code generation

	// Java and Kotlin classpath and prebuilt options
	BootClasspath     []string // Explicit bootclasspath JAR paths (prepended to all classpaths)
	ExtraJars         []string // Explicit extra JAR files or directories to inject
	PlatformClasspath []string // Explicit platform JAR paths applied to modules with no sdk_version
	PrebuiltJarDirs   []string // Directories or files containing prebuilt JARs (e.g. prebuilts/target/*/share/*)

	// Siso emits Siso-specific ninja bindings (restat_content, remote_enabled,
	// sandbox_disabled, ...) so the graph runs under `siso ninja` as a drop-in
	// Ninja replacement. Upstream Ninja rejects those bindings, hence opt-in.
	Siso bool
	// SisoRemote additionally marks pure compile actions remote_enabled for
	// RBE offloading (requires a REAPI backend configured in siso.star).
	SisoRemote bool

	// CachedSubninjas contains metadata and paths for pre-existing, valid build.ninja
	// files discovered in subdirectories that are reused via subninja directives.
	CachedSubninjas []*CachedNinjaInfo

	// Test options
	EnableTests   bool   // Enable generation of test modules (default: false)
	TestOutFile   string // Path to test Ninja build file (default: test.ninja alongside -o)
	MainNinjaFile string // Path to main Ninja build file (referenced via include in test.ninja)
}

// DefaultOptions provides sensible defaults for standalone Android builds.
func DefaultOptions(topDir, outDir string) Options {
	if topDir == "" {
		topDir = "."
	}
	if outDir == "" {
		outDir = "out"
	}
	return Options{
		TopDir:               topDir,
		OutDir:               outDir,
		TargetArch:           "arm64",
		TargetTriple:         "aarch64-linux-android",
		APILevel:             34,
		ClangPath:            "clang",
		ClangCxxPath:         "clang++",
		ArPath:               "ar",
		LdPath:               "ld.lld",
		Aapt2Path:            "aapt2",
		AndroidJarPath:       "",
		KotlincPath:          "kotlinc",
		JavacPath:            "javac",
		JarPath:              "jar",
		TurbinePath:          "turbine",
		HidlGenPath:          "hidl-gen",
		XsdcPath:             "xsdc",
		ConvLinkerConfigPath: "conv_linker_config",
		XmllintPath:          "xmllint",
		MkbootimgPath:        "mkbootimg",
		AvbtoolPath:          "avbtool",
		LpmakePath:           "lpmake",
		CompatConfigPath:     "process-compat-config",
		AidlPath:             "aidl",
		MetalavaPath:         "metalava",
		CargoPath:            "cargo",
		BindgenPath:          "bindgen",
		JavaEncoding:         "UTF-8",
		AllowMissingDeps:     true,
	}
}

// Generator translates evaluated modules into a Ninja build file.
type Generator struct {
	opts             Options
	nw               *ninja.Writer
	testNw           *ninja.Writer
	registry         *plugins.Registry
	moduleMap        map[string]*eval.EvaluatedModule
	moduleOutputs    map[string][]string
	taggedOutputs    map[string][]string
	aidlLibraries    map[string]*aidlLibraryInfo
	filegroups       map[string][]string
	emittedPhonies   map[string]bool
	topDirModules    map[string]string
	protoHeaders     map[string][]string
	aconfigHeaders   map[string][]string
	aidlHeaders      map[string][]string
	hidlPackageRoots map[string]string
	prebuiltJarIndex map[string]string
	cachedProcedures map[string]*CachedModuleProcedure

	// MissingDeps records external dependencies not found in the parsed blueprint set.
	MissingDeps []string
	// CircularDeps records circular dependency chains detected during topological sort.
	CircularDeps [][]string
}

// New creates a new Generator.
func New(opts Options, nw *ninja.Writer, reg *plugins.Registry) *Generator {
	if reg == nil {
		reg = plugins.GlobalRegistry
	}
	if opts.JavaEncoding == "" {
		opts.JavaEncoding = "UTF-8"
	}
	return &Generator{
		opts:             opts,
		nw:               nw,
		registry:         reg,
		moduleMap:        make(map[string]*eval.EvaluatedModule),
		moduleOutputs:    make(map[string][]string),
		taggedOutputs:    make(map[string][]string),
		aidlLibraries:    make(map[string]*aidlLibraryInfo),
		filegroups:       make(map[string][]string),
		emittedPhonies:   make(map[string]bool),
		topDirModules:    nil,
		protoHeaders:     make(map[string][]string),
		aconfigHeaders:   make(map[string][]string),
		aidlHeaders:      make(map[string][]string),
		hidlPackageRoots: make(map[string]string),
		cachedProcedures: make(map[string]*CachedModuleProcedure),
	}
}

// SetTestWriter configures an alternate Ninja writer for test targets.
func (g *Generator) SetTestWriter(tw *ninja.Writer) {
	g.testNw = tw
}

// GetTopDirModules scans g.opts.TopDir for component directories and module names.
// Skips build artifacts (.git, out) and toolchains (clang, rust, sdk, prebuilts).
func (g *Generator) GetTopDirModules() map[string]string {
	if g.topDirModules != nil {
		return g.topDirModules
	}
	g.topDirModules = make(map[string]string)
	top := g.opts.TopDir
	if (top == "" || top == "." || top == "/usr") && g.opts.IncludeRoot != "" {
		top = g.opts.IncludeRoot
	}
	if g.opts.IsHost || top == "" || top == "." || top == "/usr" {
		return g.topDirModules
	}
	fi, err := os.Stat(top)
	if err != nil || !fi.IsDir() {
		return g.topDirModules
	}

	skipDirs := map[string]bool{
		".git": true, ".repo": true, "out": true, "prebuilts": true, "toolchain": true,
		"clang": true, "rust": true, "sdk": true, "cts": true, "kernel": true,
		"device": true, "packages": true, "tools": true, "development": true,
		"platform_testing": true, "developers": true, "test": true, "vendor": true,
	}

	nameRegex := regexp.MustCompile(`\bname\s*:\s*"([^"]+)"`)

	_ = filepath.Walk(top, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			baseName := info.Name()
			if skipDirs[baseName] {
				return filepath.SkipDir
			}
			rel, _ := filepath.Rel(top, path)
			if strings.Count(rel, string(filepath.Separator)) > 4 {
				return filepath.SkipDir
			}

			// 1. If Android.bp or Android.bp.prebuilt exists in candidate directory, map declared module names
			for _, bpFile := range []string{"Android.bp", "Android.bp.prebuilt"} {
				bpPath := filepath.Join(path, bpFile)
				if data, err := os.ReadFile(bpPath); err == nil {
					for _, match := range nameRegex.FindAllSubmatch(data, -1) {
						mName := string(match[1])
						if existing, ok := g.topDirModules[mName]; ok {
							if fi, err := os.Stat(filepath.Join(existing, "include")); err == nil && fi.IsDir() {
								continue
							}
						}
						g.topDirModules[mName] = path
						if strings.HasSuffix(mName, "_headers") {
							tr := strings.TrimSuffix(mName, "_headers")
							if existing, ok := g.topDirModules[tr]; ok {
								if fi, err := os.Stat(filepath.Join(existing, "include")); err == nil && fi.IsDir() {
									continue
								}
							}
							g.topDirModules[tr] = path
						}
					}
				}
			}

			// 2. Map directory base name only if not already set, and only if candidate has an include directory
			if _, ok := g.topDirModules[baseName]; !ok {
				if fi, err := os.Stat(filepath.Join(path, "include")); err == nil && fi.IsDir() {
					g.topDirModules[baseName] = path
					if strings.HasSuffix(baseName, "_headers") {
						tr := strings.TrimSuffix(baseName, "_headers")
						if _, ok2 := g.topDirModules[tr]; !ok2 {
							g.topDirModules[tr] = path
						}
					}
				}
			}
		}
		return nil
	})

	return g.topDirModules
}

func (g *Generator) emitPhonyIfNeeded(target string) {
	if !g.opts.AllowMissingDeps || target == "" {
		return
	}
	if g.emittedPhonies[target] {
		return
	}
	g.emittedPhonies[target] = true
	_ = g.nw.Build(ninja.BuildEdge{
		Outputs: []string{target},
		Rule:    "phony",
	})
}

func parseTaggedLabel(label string) (string, string) {
	if idx := strings.Index(label, "{"); idx != -1 && strings.HasSuffix(label, "}") {
		return label[:idx], label[idx+1 : len(label)-1]
	}
	return label, ""
}

func (g *Generator) resolveReference(ref string) []string {
	return g.resolveReferenceWithVisited(ref, make(map[string]bool))
}

func (g *Generator) resolveReferenceWithVisited(ref string, visited map[string]bool) []string {
	if ref == "current_android_jar" || ref == "system_android_jar" {
		jar := g.resolveCurrentAndroidJar()
		if jar != "" {
			return []string{jar}
		}
	}
	if strings.HasPrefix(ref, ":") {
		label := strings.TrimPrefix(ref, ":")
		baseLabel, tag := parseTaggedLabel(label)
		if fg, ok := g.filegroups[baseLabel]; ok && len(fg) > 0 {
			if visited[baseLabel] {
				return nil
			}
			visited[baseLabel] = true
			defer func() { visited[baseLabel] = false }()

			var expanded []string
			for _, item := range fg {
				if strings.HasPrefix(item, ":") || strings.HasPrefix(item, "//") {
					expanded = append(expanded, g.resolveReferenceWithVisited(item, visited)...)
				} else {
					expanded = append(expanded, item)
				}
			}
			return expanded
		}
		if tag != "" {
			if tagged, ok := g.taggedOutputs[baseLabel+":"+tag]; ok && len(tagged) > 0 {
				return tagged
			}
		}
		if outs, ok := g.moduleOutputs[baseLabel]; ok && len(outs) > 0 {
			if tag != "" {
				var matched []string
				for _, out := range outs {
					if filepath.Base(out) == tag || strings.HasSuffix(out, tag) {
						matched = append(matched, out)
					}
				}
				if len(matched) > 0 {
					return matched
				}
			}
			return outs
		}
		if targetMod, ok := g.moduleMap[baseLabel]; ok {
			if targetMod.Type == "aconfig_declarations_group" {
				outs, _ := g.generateAconfigDeclarationsGroup(targetMod)
				if tag != "" {
					if tagged, ok := g.taggedOutputs[baseLabel+":"+tag]; ok && len(tagged) > 0 {
						return tagged
					}
				}
				return outs
			}
			if targetMod.Type == "java_aconfig_library" {
				outs, _ := g.generateJavaAconfigLibrary(targetMod)
				if tag != "" {
					if tagged, ok := g.taggedOutputs[baseLabel+":"+tag]; ok && len(tagged) > 0 {
						return tagged
					}
				}
				return outs
			}
		}
		if genMod, ok := g.moduleMap[baseLabel]; ok && (genMod.Type == "genrule" || genMod.Type == "java_genrule" || genMod.Type == "gensrcs") {
			var genOuts []string
			for _, out := range genMod.GetStringList("out") {
				fullOut := filepath.Join(g.opts.OutDir, "gen", baseLabel, out)
				if tag == "" || filepath.Base(out) == tag || strings.HasSuffix(out, tag) {
					genOuts = append(genOuts, fullOut)
				}
			}
			if len(genOuts) == 0 {
				for _, out := range genMod.GetStringList("out") {
					genOuts = append(genOuts, filepath.Join(g.opts.OutDir, "gen", baseLabel, out))
				}
			}
			return genOuts
		}
		if baseLabel == "current_android_jar" || baseLabel == "system_android_jar" {
			jar := g.resolveCurrentAndroidJar()
			if jar != "" {
				return []string{jar}
			}
		}
		if g.opts.AllowMissingDeps {
			g.emitPhonyIfNeeded(baseLabel)
			return []string{baseLabel}
		}
	} else if strings.HasPrefix(ref, "//") {
		parts := strings.Split(ref, ":")
		if len(parts) == 2 {
			label := parts[1]
			baseLabel, tag := parseTaggedLabel(label)
			if fg, ok := g.filegroups[baseLabel]; ok && len(fg) > 0 {
				if visited[baseLabel] {
					return nil
				}
				visited[baseLabel] = true
				defer func() { visited[baseLabel] = false }()

				var expanded []string
				for _, item := range fg {
					if strings.HasPrefix(item, ":") || strings.HasPrefix(item, "//") {
						expanded = append(expanded, g.resolveReferenceWithVisited(item, visited)...)
					} else {
						expanded = append(expanded, item)
					}
				}
				return expanded
			}
			if outs, ok := g.moduleOutputs[baseLabel]; ok && len(outs) > 0 {
				if tag != "" {
					var matched []string
					for _, out := range outs {
						if filepath.Base(out) == tag || strings.HasSuffix(out, tag) {
							matched = append(matched, out)
						}
					}
					if len(matched) > 0 {
						return matched
					}
				}
				return outs
			}
			if genMod, ok := g.moduleMap[baseLabel]; ok && (genMod.Type == "genrule" || genMod.Type == "java_genrule" || genMod.Type == "gensrcs") {
				var genOuts []string
				for _, out := range genMod.GetStringList("out") {
					fullOut := filepath.Join(g.opts.OutDir, "gen", baseLabel, out)
					if tag == "" || filepath.Base(out) == tag || strings.HasSuffix(out, tag) {
						genOuts = append(genOuts, fullOut)
					}
				}
				if len(genOuts) == 0 {
					for _, out := range genMod.GetStringList("out") {
						genOuts = append(genOuts, filepath.Join(g.opts.OutDir, "gen", baseLabel, out))
					}
				}
				return genOuts
			}
			if baseLabel == "current_android_jar" || baseLabel == "system_android_jar" {
				jar := g.resolveCurrentAndroidJar()
				if jar != "" {
					return []string{jar}
				}
			}
			if g.opts.AllowMissingDeps {
				g.emitPhonyIfNeeded(baseLabel)
				return []string{baseLabel}
			}
		}
		if g.opts.AllowMissingDeps {
			cleanRef := strings.TrimPrefix(ref, "//")
			g.emitPhonyIfNeeded(cleanRef)
			return []string{cleanRef}
		}
	}
	return []string{ref}
}

func isTestModule(mod *eval.EvaluatedModule) bool {
	if mod == nil {
		return false
	}
	switch mod.Type {
	case "cc_test", "cc_test_host", "cc_test_library", "art_cc_test", "art_cc_test_library",
		"cc_benchmark", "cc_benchmark_host", "cc_fuzz",
		"python_test", "python_test_host",
		"rust_test", "rust_test_host", "rust_benchmark", "rust_benchmark_host",
		"java_test", "java_test_host", "android_test", "android_test_helper_app":
		return true
	}
	return strings.Contains(mod.Type, "test") || strings.Contains(mod.Type, "benchmark") || strings.Contains(mod.Type, "fuzz")
}

// nativeModuleTypes lists the module types implemented by this generator.
// A dynamic plugin must not override them: converted Soong plugins only carry
// synthesized stubs, so letting one shadow a real implementation silently drops
// the module's actual build edges.
var nativeModuleTypes = map[string]bool{
	"aconfig_declarations_group": true,
	"aidl_interface":             true,
	"aidl_library":               true,
	"android_app":                true,
	"android_app_certificate":    true,
	"android_app_import":         true,
	"android_filesystem":         true,
	"android_library":            true,
	"android_library_import":     true,
	"art_cc_binary":              true,
	"art_cc_test":                true,
	"art_cc_test_library":        true,
	"avb_gen_vbmeta_image":       true,
	"bootimg":                    true,
	"bpf":                        true,
	"cached_procedure":           true,
	"cc_aconfig_library":         true,
	"cc_benchmark":               true,
	"cc_binary":                  true,
	"cc_binary_host":             true,
	"cc_fuzz":                    true,
	"cc_library":                 true,
	"cc_library_headers":         true,
	"cc_library_shared":          true,
	"cc_library_static":          true,
	"cc_object":                  true,
	"cc_prebuilt_binary":         true,
	"cc_test":                    true,
	"cc_test_host":               true,
	"cc_test_library":            true,
	"droiddoc":                   true,
	"droiddoc_host":              true,
	"droidstubs":                 true,
	"droidstubs_host":            true,
	"filesystem":                 true,
	"genrule":                    true,
	"gensrcs":                    true,
	"hidl_gen_headers":           true,
	"hidl_gen_sources":           true,
	"hidl_interface":             true,
	"hidl_java_constants":        true,
	"hidl_java_library":          true,
	"install_symlink":            true,
	"java_aconfig_library":       true,
	"java_binary":                true,
	"java_binary_host":           true,
	"java_import":                true,
	"java_import_host":           true,
	"java_library":               true,
	"java_library_host":          true,
	"java_library_static":        true,
	"java_plugin":                true,
	"java_sdk_library":           true,
	"java_sdk_library_import":    true,
	"java_system_modules":        true,
	"license":                    true,
	"license_kind":               true,
	"linker_config":              true,
	"logical_partition":          true,
	"ndk_library":                true,
	"package":                    true,
	"package_metadata":           true,
	"platform_compat_config":     true,
	"prebuilt_etc":               true,
	"prebuilt_etc_host":          true,
	"prebuilt_etc_xml":           true,
	"python_binary":              true,
	"python_binary_host":         true,
	"python_test_host":           true,
	"rust_bindgen":               true,
	"rust_bindgen_host":          true,
	"rust_ffi":                   true,
	"rust_ffi_host":              true,
	"rust_ffi_host_shared":       true,
	"rust_ffi_host_static":       true,
	"rust_ffi_shared":            true,
	"rust_ffi_static":            true,
	"sh_binary":                  true,
	"sh_binary_host":             true,
	"sysprop_library":            true,
	"vbmeta":                     true,
	"xsd_config":                 true,
}

// IsNativeModuleType reports whether bp2ninja implements the module type itself.
func IsNativeModuleType(t string) bool {
	return nativeModuleTypes[t]
}

// Generate emits global variables, standard rules, and module build edges.
func (g *Generator) Generate(modules []*eval.EvaluatedModule) error {
	if g.opts.Siso {
		g.nw.EnableSiso()
	}
	if err := g.emitHeader(); err != nil {
		return err
	}
	if err := g.emitStandardRules(); err != nil {
		return err
	}

	if g.opts.EnableTests && g.testNw != nil {
		g.testNw.Comment("Generated by bp2ninja: Test Suite")
		g.testNw.Comment("bp2ninja_version: " + Version)
		g.testNw.BlankLine()
		relMain := "build.ninja"
		if g.opts.MainNinjaFile != "" {
			if g.opts.TestOutFile != "" {
				if rel, err := filepath.Rel(filepath.Dir(g.opts.TestOutFile), g.opts.MainNinjaFile); err == nil {
					relMain = rel
				} else {
					relMain = filepath.Base(g.opts.MainNinjaFile)
				}
			} else {
				relMain = filepath.Base(g.opts.MainNinjaFile)
			}
		}
		if err := g.testNw.Include(relMain); err != nil {
			return fmt.Errorf("failed to write include in test ninja: %w", err)
		}
		g.testNw.BlankLine()
	}

	// Pre-register outputs and procedures from cached subninjas
	for _, sub := range g.opts.CachedSubninjas {
		// Register any custom rules defined in the cached subninja
		for _, r := range sub.CustomRules {
			if err := g.nw.Rule(r); err != nil {
				return fmt.Errorf("failed to register cached rule %s: %w", r.Name, err)
			}
		}

		for _, proc := range sub.Procedures {
			g.cachedProcedures[proc.Name] = proc
			g.moduleOutputs[proc.Name] = proc.Outputs

			var depInterfaces []interface{}
			for _, d := range proc.Dependencies {
				depInterfaces = append(depInterfaces, d)
			}
			cachedMod := &eval.EvaluatedModule{
				Name: proc.Name,
				Type: "cached_procedure",
				Dir:  proc.Dir,
				Properties: map[string]interface{}{
					"static_libs": depInterfaces,
				},
			}
			g.moduleMap[proc.Name] = cachedMod

			alreadyInModules := false
			for _, m := range modules {
				if m.Name == proc.Name {
					alreadyInModules = true
					break
				}
			}
			if !alreadyInModules {
				modules = append(modules, cachedMod)
			}
		}

		for modName, outs := range sub.ModuleOutputs {
			if _, ok := g.moduleOutputs[modName]; !ok {
				g.moduleOutputs[modName] = outs
			}
			if _, ok := g.moduleMap[modName]; !ok {
				g.moduleMap[modName] = &eval.EvaluatedModule{
					Name: modName,
					Type: "cached_procedure",
					Dir:  sub.SubDir,
				}
			}
		}
		for tag, outs := range sub.TaggedOutputs {
			g.taggedOutputs[tag] = outs
		}
		for _, t := range sub.AllTargets {
			g.emittedPhonies[t] = true
		}
	}

	modules = g.expandHidlInterfaces(modules)

	// Sort modules by internal dependencies and report missing/circular dependencies
	modules = g.SortModules(modules)

	// Invariant: Prebuilts with `prefer: true` supersede source modules of the same name.
	preferred := make(map[string]*eval.EvaluatedModule)
	for _, mod := range modules {
		if mod.Name != "" && mod.GetBool("prefer") {
			preferred[mod.Name] = mod
		}
	}
	if len(preferred) > 0 {
		for _, mod := range modules {
			if pref, ok := preferred[mod.Name]; ok && pref != mod {
				mod.Properties["enabled"] = false
			}
		}
	}

	// Index all modules and filegroups by name
	for _, mod := range modules {
		if mod.Name != "" {
			if pref, ok := preferred[mod.Name]; ok {
				g.moduleMap[mod.Name] = pref
			} else {
				g.moduleMap[mod.Name] = mod
			}
			if mod.Type == "filegroup" {
				var fgSrcs []string
				for _, s := range mod.GetStringList("srcs") {
					srcPath := s
					outDir := g.opts.OutDir
					if outDir == "" {
						outDir = "out"
					}
					if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(s) && !strings.HasPrefix(s, ":") && !strings.HasPrefix(s, outDir+"/") && s != outDir {
						srcPath = filepath.Clean(filepath.Join(mod.Dir, s))
					}
					fgSrcs = append(fgSrcs, g.expandGlob(srcPath)...)
				}
				fgExcludes := mod.GetStringList("exclude_srcs")
				fgSrcs = filterExcludeSrcs(fgSrcs, fgExcludes, mod.Dir)
				g.filegroups[mod.Name] = fgSrcs
			}
			// Pre-index srcjar outputs for android_app_import, android_app, or android_library
			if mod.Type == "android_app_import" || mod.Type == "android_app" || mod.Type == "android_library" {
				if srcjar := mod.GetString("srcjar"); srcjar != "" {
					srcjarPath := srcjar
					if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(srcjarPath) {
						srcjarPath = filepath.Clean(filepath.Join(mod.Dir, srcjarPath))
					}
					g.taggedOutputs[mod.Name+":.aapt.srcjar"] = []string{srcjarPath}
					g.taggedOutputs[mod.Name+":.srcjar"] = []string{srcjarPath}
				} else if mod.Type == "android_app" || mod.Type == "android_library" {
					srcjarPath := filepath.Join(g.opts.OutDir, "gen", mod.Name, mod.Name+".srcjar")
					g.taggedOutputs[mod.Name+":.aapt.srcjar"] = []string{srcjarPath}
					g.taggedOutputs[mod.Name+":.srcjar"] = []string{srcjarPath}
				}
			}
			// Pre-index sub-module targets for java_sdk_library
			if mod.Type == "java_sdk_library" {
				g.moduleMap[mod.Name+".impl"] = mod
				g.moduleMap[mod.Name+".stubs"] = mod
				g.moduleMap[mod.Name+".stubs.system"] = mod
				g.moduleMap[mod.Name+".stubs.module_lib"] = mod
				g.moduleMap[mod.Name+".stubs.test"] = mod
			}
		}
	}

	// Pre-index proto outputs and aidl_library modules once all modules are indexed in moduleMap
	for _, mod := range modules {
		if mod.Name == "" {
			continue
		}
		if mod.Type == "aidl_library" {
			_, _ = g.generateAidlLibrary(mod)
		}
		hasProto := false
		for _, s := range mod.GetStringList("srcs") {
			if strings.Contains(s, ".proto") {
				hasProto = true
				break
			}
		}
		if hasProto {
			for _, src := range g.ResolveSrcs(mod) {
				if strings.HasSuffix(src, ".proto") {
					pbRel := strings.TrimSuffix(src, ".proto")
					pbHdr := filepath.Join(g.opts.OutDir, "gen", mod.Name, pbRel+".pb.h")
					g.protoHeaders[mod.Name] = append(g.protoHeaders[mod.Name], pbHdr)
				}
			}
		}
	}

	// Build target filter sets for O(1) lookup
	targetSet := make(map[string]bool, len(g.opts.Targets))
	for _, t := range g.opts.Targets {
		targetSet[t] = true
	}
	excludeTargetSet := make(map[string]bool, len(g.opts.ExcludeTargets))
	for _, t := range g.opts.ExcludeTargets {
		excludeTargetSet[t] = true
	}

	var allTargets []string
	var rootTargets []string
	var anyRootTargets []string
	var allTestTargets []string
	var explicitTargets []string

	for _, mod := range modules {
		if mod.Name == "" || !mod.IsEnabled() {
			continue
		}

		// Apply target filters: -target positive filter, -exclude-target negative filter
		if len(targetSet) > 0 && !targetSet[mod.Name] {
			continue
		}
		if excludeTargetSet[mod.Name] {
			continue
		}

		isTest := isTestModule(mod)
		if isTest && !g.opts.EnableTests && !targetSet[mod.Name] {
			continue
		}

		savedNw := g.nw
		if isTest && g.opts.EnableTests && g.testNw != nil {
			g.nw = g.testNw
		}

		// 1. Check if a dynamic plugin or builtin handler handles this module type.
		// Native implementations always win: converted Soong plugins only carry
		// synthesized stubs and must not shadow real build edges.
		if handler, ok := g.registry.Get(mod.Type); ok && !IsNativeModuleType(mod.Type) {
			ctx := &plugins.PluginContext{
				ModuleName:       mod.Name,
				ModuleType:       mod.Type,
				Properties:       mod.Properties,
				TopDir:           g.opts.TopDir,
				OutDir:           g.opts.OutDir,
				BpDir:            g.opts.BpDir,
				SubDir:           mod.Dir,
				AllowMissingDeps: g.opts.AllowMissingDeps,
				NinjaWriter:      g.nw,
			}
			targets, err := handler.HandleModule(ctx)
			if isTest && g.testNw != nil {
				g.nw = savedNw
			}
			if err != nil {
				return fmt.Errorf("plugin failed for module %s (%s): %w", mod.Name, mod.Type, err)
			}
			g.moduleOutputs[mod.Name] = targets
			if isTest {
				allTestTargets = append(allTestTargets, targets...)
				continue
			}
			if mod.Dir == "" || mod.Dir == "." {
				anyRootTargets = append(anyRootTargets, targets...)
			}
			allTargets = append(allTargets, targets...)
			if mod.Dir == "" || mod.Dir == "." {
				rootTargets = append(rootTargets, targets...)
			}
			continue
		}

		// Standard module generators
		if strings.HasSuffix(mod.Type, "_defaults") || strings.HasSuffix(mod.Type, "_default") || mod.Type == "defaults" {
			if isTest && g.testNw != nil {
				g.nw = savedNw
			}
			continue
		}

		var targets []string
		var err error

		switch mod.Type {
		case "cached_procedure":
			proc := g.cachedProcedures[mod.Name]
			if proc != nil {
				targets, err = g.emitCachedProcedure(proc)
			}
		case "package", "license", "license_kind", "package_metadata",
			"soong_namespace", "soong_config_module_type", "soong_config_string_variable",
			"soong_config_bool_variable", "soong_config_module_type_import",
			"filegroup", "phony", "ndk_headers", "vintf_fragment",
			"cc_defaults", "java_defaults", "art_cc_defaults", "art_global_defaults",
			"hidl_package_root":
			// Declarative meta-modules in generic BP: no direct build action
			continue
		case "install_symlink":
			targets, err = g.generateInstallSymlink(mod)
		case "android_filesystem", "filesystem":
			targets, err = g.generateFilesystem(mod)
		case "cc_object":
			targets, err = g.generateCcObject(mod)
		case "bpf":
			targets, err = g.generateBpf(mod)
		case "sysprop_library":
			targets, err = g.generateSyspropLibrary(mod)
		case "ndk_library":
			targets, err = g.generateNdkLibrary(mod)
		case "hidl_gen_sources":
			targets, err = g.generateHidlGenSources(mod)
		case "hidl_gen_headers":
			targets, err = g.generateHidlGenHeaders(mod)
		case "hidl_java_library":
			targets, err = g.generateHidlJavaLibrary(mod)
		case "hidl_java_constants":
			targets, err = g.generateHidlJavaConstants(mod)
		case "hidl_interface":
			targets, err = g.generateHidlInterface(mod)
		case "cc_binary", "cc_binary_host", "art_cc_binary":
			if mod.IsHostOnly() {
				if prebuilt := g.findPrebuiltHostTool(mod.Name); prebuilt != "" {
					g.moduleOutputs[mod.Name] = []string{prebuilt}
					continue
				}
			}
			targets, err = g.generateCcBinary(mod)
		case "cc_library", "cc_library_shared", "cc_library_static", "cc_library_headers",
			"cc_library_host", "cc_library_host_shared", "cc_library_host_static",
			"art_cc_library", "art_cc_library_static":
			targets, err = g.generateCcLibrary(mod)
		case "cc_test", "cc_benchmark", "cc_test_host", "cc_fuzz", "art_cc_test", "art_cc_test_library", "cc_test_library":
			targets, err = g.generateCcTest(mod)
		case "android_app":
			targets, err = g.generateAndroidApp(mod)
		case "android_app_import":
			targets, err = g.generateAndroidAppImport(mod)
		case "android_app_certificate":
			// Certificate declarations define signing key/cert pairs, not a runnable APK
			targets = []string{}
		case "android_library":
			targets, err = g.generateAndroidLibrary(mod)
		case "java_library", "java_library_host", "java_library_static", "java_plugin":
			targets, err = g.generateJavaLibrary(mod)
		case "java_sdk_library":
			targets, err = g.generateJavaSdkLibrary(mod)
		case "java_import", "java_import_host", "android_library_import":
			targets, err = g.generateJavaImport(mod)
		case "java_sdk_library_import":
			targets, err = g.generateJavaSdkLibraryImport(mod)
		case "java_binary", "java_binary_host":
			if mod.IsHostOnly() {
				if prebuilt := g.findPrebuiltHostTool(mod.Name); prebuilt != "" {
					g.moduleOutputs[mod.Name] = []string{prebuilt}
					continue
				}
			}
			targets, err = g.generateJavaBinary(mod)
		case "genrule":
			targets, err = g.generateGenrule(mod)
		case "gensrcs":
			targets, err = g.generateGensrcs(mod)
		case "prebuilt_etc", "prebuilt_etc_host", "sh_binary", "sh_binary_host", "cc_prebuilt_binary",
			"cc_prebuilt_library", "cc_prebuilt_library_shared", "cc_prebuilt_library_static":
			targets, err = g.generatePrebuilt(mod)
		case "python_binary", "python_binary_host", "python_test_host":
			targets, err = g.generatePythonBinary(mod)
		case "java_aconfig_library":
			targets, err = g.generateJavaAconfigLibrary(mod)
		case "aconfig_declarations_group":
			targets, err = g.generateAconfigDeclarationsGroup(mod)
		case "cc_aconfig_library":
			targets, err = g.generateCcAconfigLibrary(mod)
		case "xsd_config":
			targets, err = g.generateXsdConfig(mod)
		case "linker_config":
			targets, err = g.generateLinkerConfig(mod)
		case "prebuilt_etc_xml":
			targets, err = g.generatePrebuiltEtcXml(mod)
		case "aidl_library":
			targets, err = g.generateAidlLibrary(mod)
		case "bootimg":
			targets, err = g.generateBootimg(mod)
		case "vbmeta", "avb_gen_vbmeta_image":
			targets, err = g.generateVbmeta(mod)
		case "logical_partition":
			targets, err = g.generateLogicalPartition(mod)
		case "platform_compat_config":
			targets, err = g.generatePlatformCompatConfig(mod)
		case "java_system_modules":
			targets, err = g.generateJavaSystemModules(mod)
		case "rust_ffi", "rust_ffi_shared", "rust_ffi_static", "rust_ffi_host", "rust_ffi_host_shared", "rust_ffi_host_static",
			"rust_library", "rust_library_host", "rust_library_rlib", "rust_library_dylib", "rust_library_host_rlib", "rust_library_host_dylib",
			"rust_binary", "rust_binary_host", "rust_proc_macro":
			targets, err = g.generateRustModule(mod)
		case "rust_bindgen", "rust_bindgen_host":
			targets, err = g.generateRustBindgen(mod)
		case "aidl_interface":
			targets, err = g.generateAidlInterface(mod)
		case "droidstubs", "droidstubs_host", "droiddoc", "droiddoc_host":
			targets, err = g.generateDroidstubs(mod)
		default:
			// Fallback only: Pattern recognition heuristic when no plugin or handler exists
			targets, err = g.autoDeriveFallback(mod)
		}

		if err != nil {
			if isTest && g.testNw != nil {
				g.nw = savedNw
			}
			return fmt.Errorf("failed generating module %s: %w", mod.Name, err)
		}
		g.moduleOutputs[mod.Name] = targets
		if targetSet[mod.Name] {
			explicitTargets = append(explicitTargets, targets...)
		}
		if len(targets) > 0 {
			g.nw.Comment(fmt.Sprintf("bp2ninja_module: %s %s %s", mod.Name, mod.Type, strings.Join(targets, " ")))
		}
		if isTest && g.testNw != nil {
			g.nw = savedNw
		}
		if isTest {
			allTestTargets = append(allTestTargets, targets...)
			continue
		}

		// Header-only and metadata modules produce phony/marker targets rather than
		// build deliverables; keep them out of default root targets so a root-level
		// cc_library_headers does not mask child binaries/libraries from Ninja.
		isNonDeliverable := mod.Type == "cc_library_headers" || mod.Type == "java_system_modules" ||
			mod.Type == "aconfig_declarations_group" || mod.Type == "platform_compat_config" ||
			mod.Type == "aidl_library" || mod.Type == "android_app_certificate"
		if !isNonDeliverable {
			if mod.Dir == "" || mod.Dir == "." {
				anyRootTargets = append(anyRootTargets, targets...)
			}
			allTargets = append(allTargets, targets...)
			if mod.Dir == "" || mod.Dir == "." {
				rootTargets = append(rootTargets, targets...)
			}
		}
	}

	if g.opts.EnableTests && g.testNw == nil {
		allTargets = append(allTargets, allTestTargets...)
	}

	// Emit missing dependency phonies needed by cached subninjas if not already satisfied
	if g.opts.AllowMissingDeps {
		for _, sub := range g.opts.CachedSubninjas {
			for _, missing := range sub.MissingDeps {
				g.emitPhonyIfNeeded(missing)
			}
		}

		for _, in := range g.nw.ReferencedInputs() {
			if g.nw.IsTargetDefined(in) {
				continue
			}
			absPath := in
			if !filepath.IsAbs(absPath) && g.opts.TopDir != "" {
				absPath = filepath.Join(g.opts.TopDir, in)
			}
			if _, err := os.Stat(absPath); err == nil {
				continue
			}
			g.emitPhonyIfNeeded(in)
		}
	}

	if g.opts.EnableTests && g.testNw != nil && g.opts.AllowMissingDeps {
		savedNw := g.nw
		g.nw = g.testNw
		for _, in := range g.testNw.ReferencedInputs() {
			if g.testNw.IsTargetDefined(in) || savedNw.IsTargetDefined(in) {
				continue
			}
			absPath := in
			if !filepath.IsAbs(absPath) && g.opts.TopDir != "" {
				absPath = filepath.Join(g.opts.TopDir, in)
			}
			if _, err := os.Stat(absPath); err == nil {
				continue
			}
			g.emitPhonyIfNeeded(in)
		}
		g.nw = savedNw
	}

	defaultTargets := rootTargets
	if len(explicitTargets) > 0 {
		defaultTargets = explicitTargets
	} else if len(defaultTargets) == 0 && len(anyRootTargets) > 0 {
		defaultTargets = anyRootTargets
	}
	if len(defaultTargets) == 0 && len(allTargets) <= 50 {
		defaultTargets = allTargets
	}

	var cleanDefaultTargets []string
	for _, dt := range defaultTargets {
		if strings.HasPrefix(dt, g.opts.OutDir) {
			cleanDefaultTargets = append(cleanDefaultTargets, dt)
		}
	}

	if len(cleanDefaultTargets) > 0 {
		g.nw.BlankLine()
		g.nw.Default(cleanDefaultTargets...)
	}

	if g.opts.EnableTests && g.testNw != nil {
		var cleanTestTargets []string
		for _, tt := range allTestTargets {
			if strings.HasPrefix(tt, g.opts.OutDir) {
				cleanTestTargets = append(cleanTestTargets, tt)
			}
		}
		if len(cleanTestTargets) == 0 && len(allTestTargets) > 0 {
			cleanTestTargets = allTestTargets
		}
		cleanTestTargets = dedup(cleanTestTargets)
		if len(cleanTestTargets) > 0 {
			g.testNw.BlankLine()
			g.testNw.Default(cleanTestTargets...)
		}
		if err := g.testNw.Flush(); err != nil {
			return fmt.Errorf("failed to flush test ninja writer: %w", err)
		}
	}

	return g.nw.Flush()
}

func (g *Generator) resolveDepTarget(in string) string {
	if in == "" || strings.HasPrefix(in, "$") {
		return in
	}
	if outs, ok := g.moduleOutputs[in]; ok && len(outs) > 0 {
		return outs[0]
	}
	base := filepath.Base(in)
	stem := strings.TrimSuffix(strings.TrimSuffix(base, ".so"), ".a")
	stemClean := strings.TrimPrefix(stem, "lib")

	lookupKeys := []string{stem, stemClean, "lib" + stemClean}
	for _, key := range lookupKeys {
		if outs, ok := g.moduleOutputs[key]; ok && len(outs) > 0 {
			// Prefer an exact basename match if present (e.g. parent_dep.a vs libparent_dep.a)
			for _, o := range outs {
				if filepath.Base(o) == base {
					return o
				}
			}
			return outs[0]
		}
	}
	return in
}

func (g *Generator) emitCachedProcedure(proc *CachedModuleProcedure) ([]string, error) {
	for _, edge := range proc.Edges {
		rebasedInputs := make([]string, len(edge.Inputs))
		for i, in := range edge.Inputs {
			rebasedInputs[i] = g.resolveDepTarget(in)
		}
		rebasedImplicits := make([]string, len(edge.ImplicitInputs))
		for i, in := range edge.ImplicitInputs {
			rebasedImplicits[i] = g.resolveDepTarget(in)
		}
		rebasedOrderOnly := make([]string, len(edge.OrderOnlyInputs))
		for i, in := range edge.OrderOnlyInputs {
			rebasedOrderOnly[i] = g.resolveDepTarget(in)
		}

		b := ninja.BuildEdge{
			Outputs:         edge.Outputs,
			ImplicitOutputs: edge.ImplicitOutputs,
			Rule:            edge.Rule,
			Inputs:          rebasedInputs,
			Implicits:       rebasedImplicits,
			OrderOnly:       rebasedOrderOnly,
			Variables:       edge.Variables,
		}
		if err := g.nw.Build(b); err != nil {
			return nil, err
		}
	}
	return proc.Outputs, nil
}

func (g *Generator) emitHeader() error {
	g.nw.Comment("Generated by bp2ninja (Standalone Android.bp to Ninja Converter)")
	g.nw.Comment("bp2ninja_version: " + Version)
	g.nw.Comment("Dependency checks bypassed for rapid standalone iteration")
	g.nw.BlankLine()
	g.nw.Variable("ninja_required_version", "1.7.0")
	g.nw.Variable("builddir", g.opts.OutDir)
	relTop := g.opts.TopDir
	if relTop == "" {
		relTop = "."
	}
	g.nw.Variable("top", relTop)
	ccPath := g.opts.ClangPath
	cxxPath := g.opts.ClangCxxPath
	arPath := g.opts.ArPath
	ldPath := g.opts.LdPath
	if ldPath == "" {
		ldPath = "ld.lld"
	}
	sysrootVal := g.opts.SysrootDir

	if g.opts.NDKDir != "" {
		ndkVal := g.opts.NDKDir
		g.nw.Variable("ndk", ndkVal)
		if strings.HasPrefix(sysrootVal, g.opts.NDKDir) {
			sysrootVal = "$ndk" + strings.TrimPrefix(sysrootVal, g.opts.NDKDir)
		}
		if strings.HasPrefix(ccPath, g.opts.NDKDir) {
			ccPath = "$ndk" + strings.TrimPrefix(ccPath, g.opts.NDKDir)
		}
		if strings.HasPrefix(cxxPath, g.opts.NDKDir) {
			cxxPath = "$ndk" + strings.TrimPrefix(cxxPath, g.opts.NDKDir)
		}
		if strings.HasPrefix(arPath, g.opts.NDKDir) {
			arPath = "$ndk" + strings.TrimPrefix(arPath, g.opts.NDKDir)
		}
		if strings.HasPrefix(ldPath, g.opts.NDKDir) {
			ldPath = "$ndk" + strings.TrimPrefix(ldPath, g.opts.NDKDir)
		}
	}
	if sysrootVal != "" {
		g.nw.Variable("sysroot", sysrootVal)
	}
	g.nw.Variable("cc", ccPath)
	g.nw.Variable("cxx", cxxPath)
	g.nw.Variable("ar", arPath)
	g.nw.Variable("ld", ldPath)
	stripPath := g.opts.StripPath
	if stripPath == "" {
		if g.opts.NDKDir != "" {
			ndkStrip := filepath.Join(g.opts.NDKDir, "toolchains/llvm/prebuilt/linux-x86_64/bin/llvm-strip")
			if fi, err := os.Stat(ndkStrip); err == nil && !fi.IsDir() {
				stripPath = "$ndk" + strings.TrimPrefix(ndkStrip, g.opts.NDKDir)
			}
		}
	}
	if stripPath == "" || stripPath == "llvm-strip" {
		if g.opts.NDKDir != "" {
			ndkStrip := filepath.Join(g.opts.NDKDir, "toolchains/llvm/prebuilt/linux-x86_64/bin/llvm-strip")
			if fi, err := os.Stat(ndkStrip); err == nil && !fi.IsDir() {
				stripPath = "$ndk" + strings.TrimPrefix(ndkStrip, g.opts.NDKDir)
			}
		}
		if stripPath == "" || stripPath == "llvm-strip" {
			if p, err := exec.LookPath("llvm-strip"); err == nil && p != "" {
				stripPath = p
			} else if p, err := exec.LookPath("strip"); err == nil && p != "" {
				stripPath = p
			} else {
				stripPath = "llvm-strip"
			}
		}
	}
	if g.opts.NDKDir != "" && strings.HasPrefix(stripPath, g.opts.NDKDir) {
		stripPath = "$ndk" + strings.TrimPrefix(stripPath, g.opts.NDKDir)
	}
	g.nw.Variable("strip", stripPath)

	objcopyPath := g.opts.ObjcopyPath
	if objcopyPath == "" {
		if g.opts.NDKDir != "" {
			ndkObjcopy := filepath.Join(g.opts.NDKDir, "toolchains/llvm/prebuilt/linux-x86_64/bin/llvm-objcopy")
			if fi, err := os.Stat(ndkObjcopy); err == nil && !fi.IsDir() {
				objcopyPath = "$ndk" + strings.TrimPrefix(ndkObjcopy, g.opts.NDKDir)
			}
		}
	}
	if objcopyPath == "" {
		if g.opts.ClangCxxPath != "" {
			cand := filepath.Join(filepath.Dir(g.opts.ClangCxxPath), "llvm-objcopy")
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				objcopyPath = cand
			}
		}
	}
	if objcopyPath == "" || objcopyPath == "llvm-objcopy" {
		if g.opts.NDKDir != "" {
			ndkObjcopy := filepath.Join(g.opts.NDKDir, "toolchains/llvm/prebuilt/linux-x86_64/bin/llvm-objcopy")
			if fi, err := os.Stat(ndkObjcopy); err == nil && !fi.IsDir() {
				objcopyPath = "$ndk" + strings.TrimPrefix(ndkObjcopy, g.opts.NDKDir)
			}
		}
		if objcopyPath == "" || objcopyPath == "llvm-objcopy" {
			if p, err := exec.LookPath("llvm-objcopy"); err == nil && p != "" {
				objcopyPath = p
			} else if p, err := exec.LookPath("objcopy"); err == nil && p != "" {
				objcopyPath = p
			} else {
				objcopyPath = "llvm-objcopy"
			}
		}
	}
	if g.opts.NDKDir != "" && strings.HasPrefix(objcopyPath, g.opts.NDKDir) {
		objcopyPath = "$ndk" + strings.TrimPrefix(objcopyPath, g.opts.NDKDir)
	}
	g.nw.Variable("objcopy", objcopyPath)

	aapt2Path := g.opts.Aapt2Path
	if aapt2Path == "" || aapt2Path == "aapt2" {
		if g.opts.TopDir != "" {
			if prebuilt := g.findPrebuiltHostTool("aapt2"); prebuilt != "" {
				aapt2Path = prebuilt
			}
		}
		if aapt2Path == "" || aapt2Path == "aapt2" {
			if p, err := exec.LookPath("aapt2"); err == nil && p != "" {
				aapt2Path = p
			} else if prebuilt := g.findPrebuiltHostTool("aapt2"); prebuilt != "" {
				aapt2Path = prebuilt
			}
		}
	}
	if aapt2Path == "" {
		aapt2Path = "aapt2"
	}
	g.nw.Variable("aapt2", aapt2Path)

	kotlincPath := g.opts.KotlincPath
	if kotlincPath == "" || kotlincPath == "kotlinc" {
		if g.opts.TopDir != "" {
			cand := filepath.Join(g.opts.TopDir, "external", "kotlinc", "bin", "kotlinc")
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				kotlincPath = cand
			} else if prebuilt := g.findPrebuiltHostTool("kotlinc"); prebuilt != "" {
				kotlincPath = prebuilt
			}
		}
		if kotlincPath == "" || kotlincPath == "kotlinc" {
			if p, err := exec.LookPath("kotlinc"); err == nil && p != "" {
				kotlincPath = p
			} else if prebuilt := g.findPrebuiltHostTool("kotlinc"); prebuilt != "" {
				kotlincPath = prebuilt
			}
		}
	}
	if kotlincPath == "" {
		kotlincPath = "kotlinc"
	}
	g.nw.Variable("kotlinc", kotlincPath)

	javacPath := g.opts.JavacPath
	if javacPath == "" || javacPath == "javac" {
		if g.opts.TopDir != "" {
			if prebuilt := g.findPrebuiltHostTool("javac"); prebuilt != "" {
				javacPath = prebuilt
			}
		}
		if javacPath == "" || javacPath == "javac" {
			if p, err := exec.LookPath("javac"); err == nil && p != "" {
				javacPath = p
			}
		}
	}
	if javacPath == "" {
		javacPath = "javac"
	}
	g.nw.Variable("javac", javacPath)

	jarPath := g.opts.JarPath
	if jarPath == "" || jarPath == "jar" {
		if g.opts.TopDir != "" {
			if prebuilt := g.findPrebuiltHostTool("jar"); prebuilt != "" {
				jarPath = prebuilt
			}
		}
		if jarPath == "" || jarPath == "jar" {
			if p, err := exec.LookPath("jar"); err == nil && p != "" {
				jarPath = p
			}
		}
	}
	if jarPath == "" {
		jarPath = "jar"
	}
	g.nw.Variable("jar", jarPath)

	turbinePath := g.opts.TurbinePath
	if turbinePath == "" || turbinePath == "turbine" {
		if g.opts.TopDir != "" {
			if prebuilt := g.findPrebuiltHostTool("turbine"); prebuilt != "" {
				turbinePath = prebuilt
			}
		}
		if turbinePath == "" || turbinePath == "turbine" {
			if p, err := exec.LookPath("turbine"); err == nil && p != "" {
				turbinePath = p
			} else if prebuilt := g.findPrebuiltHostTool("turbine"); prebuilt != "" {
				turbinePath = prebuilt
			}
		}
	}
	if turbinePath == "" {
		turbinePath = "turbine"
	}
	g.nw.Variable("turbine", turbinePath)
	hidlGenPath := g.opts.HidlGenPath
	if hidlGenPath == "" {
		hidlGenPath = "hidl-gen"
	}
	g.nw.Variable("hidl_gen", hidlGenPath)

	xsdcPath := g.opts.XsdcPath
	if xsdcPath == "" {
		xsdcPath = "xsdc"
	}
	g.nw.Variable("xsdc", xsdcPath)

	convLinkerConfigPath := g.opts.ConvLinkerConfigPath
	if convLinkerConfigPath == "" {
		convLinkerConfigPath = "conv_linker_config"
	}
	g.nw.Variable("conv_linker_config", convLinkerConfigPath)

	xmllintPath := g.opts.XmllintPath
	if xmllintPath == "" {
		xmllintPath = "xmllint"
	}
	g.nw.Variable("xmllint", xmllintPath)

	mkbootimgPath := g.opts.MkbootimgPath
	if mkbootimgPath == "" {
		mkbootimgPath = "mkbootimg"
	}
	g.nw.Variable("mkbootimg", mkbootimgPath)

	avbtoolPath := g.opts.AvbtoolPath
	if avbtoolPath == "" {
		avbtoolPath = "avbtool"
	}
	g.nw.Variable("avbtool", avbtoolPath)

	lpmakePath := g.opts.LpmakePath
	if lpmakePath == "" {
		lpmakePath = "lpmake"
	}
	g.nw.Variable("lpmake", lpmakePath)

	compatConfigPath := g.opts.CompatConfigPath
	if compatConfigPath == "" {
		compatConfigPath = "process-compat-config"
	}
	g.nw.Variable("process_compat_config", compatConfigPath)

	cargoPath := g.opts.CargoPath
	if cargoPath == "" {
		cargoPath = "cargo"
	}
	g.nw.Variable("cargo", cargoPath)

	bindgenPath := g.opts.BindgenPath
	if bindgenPath == "" {
		bindgenPath = "bindgen"
	}
	g.nw.Variable("bindgen", bindgenPath)

	aidlPath := g.opts.AidlPath
	if aidlPath == "" {
		aidlPath = "aidl"
	}
	g.nw.Variable("aidl", aidlPath)

	metalavaPath := g.opts.MetalavaPath
	if metalavaPath == "" {
		metalavaPath = "metalava"
	}
	g.nw.Variable("metalava", metalavaPath)
	g.nw.BlankLine()
	return nil
}

func (g *Generator) emitStandardRules() error {
	// CC Compile
	if err := g.nw.Rule(ninja.Rule{
		Name:          "cc_compile",
		Command:       "$cc -MD -MF $out.d $cflags $includes -c $in -o $out",
		DepFile:       "$out.d",
		Deps:          "gcc",
		Description:   "CC $out",
		RemoteEnabled: g.opts.SisoRemote,
	}); err != nil {
		return err
	}

	// CC Preprocess (when -E is specified in flags)
	if err := g.nw.Rule(ninja.Rule{
		Name:          "cc_preprocess",
		Command:       "$cc -MD -MF $out.d $cflags $includes -o $out $in",
		DepFile:       "$out.d",
		Deps:          "gcc",
		Description:   "CC_PREPROCESS $out",
		RemoteEnabled: g.opts.SisoRemote,
	}); err != nil {
		return err
	}

	// AS Compile (Assembly pipeline using asflags without C headers)
	if err := g.nw.Rule(ninja.Rule{
		Name:          "as_compile",
		Command:       "$cc -MD -MF $out.d $asflags $includes -c $in -o $out",
		DepFile:       "$out.d",
		Deps:          "gcc",
		Description:   "AS $out",
		RemoteEnabled: g.opts.SisoRemote,
	}); err != nil {
		return err
	}

	// Partial Link (Combine object files using ld.lld -r)
	if err := g.nw.Rule(ninja.Rule{
		Name:        "partial_link",
		Command:     "$ld -r -o $out $in $ldflags",
		Description: "PARTIAL_LINK $out",
	}); err != nil {
		return err
	}

	// Archive Static Library via MRI script (Composite archives)
	if err := g.nw.Rule(ninja.Rule{
		Name:            "ar_mri",
		Command:         "bash -c \"$cmd\"",
		Description:     "AR_MRI $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Generate Linker Version Script
	if err := g.nw.Rule(ninja.Rule{
		Name:            "gen_version_script",
		Command:         "bash -c \"$cmd\"",
		Description:     "VERSION_SCRIPT $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// CXX Compile
	if err := g.nw.Rule(ninja.Rule{
		Name:          "cxx_compile",
		Command:       "$cxx -MD -MF $out.d $cflags $includes -c $in -o $out",
		DepFile:       "$out.d",
		Deps:          "gcc",
		Description:   "CXX $out",
		RemoteEnabled: g.opts.SisoRemote,
	}); err != nil {
		return err
	}

	// CXX Preprocess (when -E is specified in flags)
	if err := g.nw.Rule(ninja.Rule{
		Name:          "cxx_preprocess",
		Command:       "$cxx -MD -MF $out.d $cflags $includes -o $out $in",
		DepFile:       "$out.d",
		Deps:          "gcc",
		Description:   "CXX_PREPROCESS $out",
		RemoteEnabled: g.opts.SisoRemote,
	}); err != nil {
		return err
	}

	// Link Shared Library
	if err := g.nw.Rule(ninja.Rule{
		Name:        "link_shared",
		Command:     "$cxx -shared -Wl,-soname,$soname -o $out $in $ldflags $libs",
		Description: "LINK_SHARED $out",
	}); err != nil {
		return err
	}

	// NASM Assembly (x86 SIMD .asm sources; needs nasm on PATH)
	if err := g.nw.Rule(ninja.Rule{
		Name:        "asm_nasm",
		Command:     "nasm -f elf64 -DELF $asflags -o $out $in",
		Description: "NASM $out",
	}); err != nil {
		return err
	}

	// Link Executable Binary
	if err := g.nw.Rule(ninja.Rule{
		Name:        "link_binary",
		Command:     "$cxx -o $out $in $ldflags $libs",
		Description: "LINK_BINARY $out",
	}); err != nil {
		return err
	}

	// Prefix symbols in binary or object (e.g. __dl_ for linker64)
	if err := g.nw.Rule(ninja.Rule{
		Name:        "prefix_symbols",
		Command:     "$objcopy --prefix-symbols=$prefix $in $out",
		Description: "PREFIX_SYMBOLS $out",
	}); err != nil {
		return err
	}

	// Java Compile
	if err := g.nw.Rule(ninja.Rule{
		Name:            "javac_compile",
		Command:         "$cmd",
		Description:     "JAVAC $out",
		RspFile:         "${out}.rsp",
		RspContent:      "$rspcontent",
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Kotlin Compile
	if err := g.nw.Rule(ninja.Rule{
		Name:            "kotlinc_compile",
		Command:         "$cmd",
		Description:     "KOTLINC $out",
		RspFile:         "${out}.rsp",
		RspContent:      "$rspcontent",
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Kotlin + Java Compile
	if err := g.nw.Rule(ninja.Rule{
		Name:            "kotlin_java_compile",
		Command:         "$cmd",
		Description:     "KOTLINC/JAVAC $out",
		RspFile:         "${out}.rsp",
		RspContent:      "$rspcontent",
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Kotlin + Java KAPT Compile
	if err := g.nw.Rule(ninja.Rule{
		Name:            "kotlin_java_kapt_compile",
		Command:         "$cmd",
		Description:     "KAPT/KOTLINC/JAVAC $out",
		RspFile:         "${out}.rsp",
		RspContent:      "$rspcontent",
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Turbine Compile (header-only compilation)
	if err := g.nw.Rule(ninja.Rule{
		Name:            "turbine_compile",
		Command:         "$cmd",
		Description:     "TURBINE $out",
		RspFile:         "${out}.rsp",
		RspContent:      "$rspcontent",
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Logtags Compile
	if err := g.nw.Rule(ninja.Rule{
		Name:            "logtags_compile",
		Command:         "bash -c 'mkdir -p $$(dirname $out) && python3 $top/build/make/tools/java-event-log-tags.py -o $out $in'",
		Description:     "LOGTAGS $out",
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Archive Static Library
	if err := g.nw.Rule(ninja.Rule{
		Name:          "archive_static",
		Command:       "rm -f $out && $ar rcs $out $in",
		Description:   "AR $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Copy file
	if err := g.nw.Rule(ninja.Rule{
		Name:          "copy",
		Command:       "cp -f $in $out",
		Description:   "COPY $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// AAR extract classes.jar
	if err := g.nw.Rule(ninja.Rule{
		Name:          "aar_extract_classes",
		Command:       "bp2ninja aar-classes -in $in -out $out",
		Description:   "AAR_EXTRACT $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Copy executable binary/script
	if err := g.nw.Rule(ninja.Rule{
		Name:          "copy_executable",
		Command:       "cp -f $in $out && chmod +x $out",
		Description:   "COPY_BIN $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Python executable binary wrapper
	if err := g.nw.Rule(ninja.Rule{
		Name:            "python_binary",
		Command:         "mkdir -p $$(dirname $out) && printf '#!/bin/sh\\nexport PYTHONPATH=\"$$PWD\":$$PYTHONPATH\\nexec python3 \"$in\" \"$$@\"\\n' > $out && chmod +x $out",
		Description:     "PY_BIN $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Custom Genrule
	if err := g.nw.Rule(ninja.Rule{
		Name:            "genrule_cmd",
		Command:         "$cmd",
		Description:     "GEN $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Protoc: emit C++ from .proto. Recipe build env pins /tmp/pbc/protoc321
	// via $PROTOC (ABI-matched to the fleet runtime); fall back to PATH protoc or authentic prebuilt.
	protocCmd := "$${PROTOC:-protoc}"
	if envProtoc := os.Getenv("PROTOC"); envProtoc != "" {
		protocCmd = envProtoc
	} else if _, err := exec.LookPath("aprotoc"); err == nil {
		protocCmd = "$${PROTOC:-aprotoc}"
	} else if _, err := exec.LookPath("protoc"); err == nil {
		protocCmd = "$${PROTOC:-protoc}"
	} else if g.opts.TopDir != "" {
		aprotocCand := filepath.Join(g.opts.TopDir, "prebuilts/external/protobuf/host/bin/aprotoc")
		if fi, err := os.Stat(aprotocCand); err == nil && !fi.IsDir() {
			protocCmd = fmt.Sprintf("$${PROTOC:-%s}", aprotocCand)
		}
	}
	if err := g.nw.Rule(ninja.Rule{
		Name:          "protoc",
		Command:       fmt.Sprintf("mkdir -p $$(dirname $out) && %s $protoc_args", protocCmd),
		Description:   "PROTOC $in",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Symlink
	if err := g.nw.Rule(ninja.Rule{
		Name:          "symlink",
		Command:       "mkdir -p $$(dirname $out) && rm -f $out && ln -sf $symlink_target $out",
		Description:   "SYMLINK $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// BPF program compile (upstream `bpf` module: clang --target=bpf)
	if err := g.nw.Rule(ninja.Rule{
		Name:          "bpf_compile",
		Command:       "$cc --target=bpf -MD -MF $out.d $cflags -c $in -o $out",
		DepFile:       "$out.d",
		Deps:          "gcc",
		Description:   "BPF $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// BPF strip: remove BTF relocation sections like upstream llvm-strip rule
	if err := g.nw.Rule(ninja.Rule{
		Name:          "bpf_strip",
		Command:       "$strip --strip-unneeded --remove-section=.rel.BTF --remove-section=.rel.BTF.ext --remove-section=.BTF.ext $in -o $out",
		Description:   "BPF_STRIP $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Sysprop C++ codegen (platform sysprop tool: sysprop_cpp or sysprop-cli)
	syspropCppCmd := "$${SYSPROP_CPP:-sysprop_cpp}"
	if p, err := exec.LookPath("sysprop_cpp"); err == nil && p != "" {
		syspropCppCmd = p
	} else if p, err := exec.LookPath("sysprop-cli"); err == nil && p != "" {
		syspropCppCmd = p
	} else if hostSyspropCpp := g.findPrebuiltHostTool("sysprop_cpp"); hostSyspropCpp != "" {
		syspropCppCmd = hostSyspropCpp
	}
	syspropCommand := "set -- $out; outdir=$$(dirname $$1) && mkdir -p $$outdir && " +
		"if command -v " + syspropCppCmd + " >/dev/null 2>&1; then " +
		syspropCppCmd + " --header-dir $$outdir --public-header-dir $$outdir --source-dir $$outdir --include-name $$(basename $in).h $in && " +
		"if [ ! -f $$outdir/$$(basename $in .sysprop).h ]; then ln -sf $$(basename $in).h $$outdir/$$(basename $in .sysprop).h; fi; " +
		"else $${SYSPROP_CLI:-sysprop-cli} --cpp $in $$outdir; fi"
	if err := g.nw.Rule(ninja.Rule{
		Name:            "sysprop_cpp",
		Command:         syspropCommand,
		Description:     "SYSPROP $in",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Sysprop Java library codegen + compilation
	if err := g.nw.Rule(ninja.Rule{
		Name:            "sysprop_library_java",
		Command:         "$cmd",
		Description:     "SYSPROP_JAVA $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// HIDL C++ sources codegen
	if err := g.nw.Rule(ninja.Rule{
		Name:            "hidl_cpp_sources",
		Command:         "mkdir -p $gen_dir && $${HIDL_GEN:-$hidl_gen} -R -p . -o $gen_dir -L c++-sources $options $fq_name",
		Description:     "HIDL_CPP_SRCS $fq_name",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// HIDL C++ headers codegen
	if err := g.nw.Rule(ninja.Rule{
		Name:            "hidl_cpp_headers",
		Command:         "mkdir -p $gen_dir && $${HIDL_GEN:-$hidl_gen} -R -p . -o $gen_dir -L c++-headers $options $fq_name",
		Description:     "HIDL_CPP_HDRS $fq_name",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// HIDL Java interface codegen and JAR packaging
	if err := g.nw.Rule(ninja.Rule{
		Name:            "hidl_java",
		Command:         "bash -c \"$cmd\"",
		Description:     "HIDL_JAVA $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// HIDL Java constants codegen and JAR packaging
	if err := g.nw.Rule(ninja.Rule{
		Name:            "hidl_java_constants",
		Command:         "bash -c \"$cmd\"",
		Description:     "HIDL_JAVA_CONSTANTS $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// XSDC C++ codegen
	if err := g.nw.Rule(ninja.Rule{
		Name:            "xsdc_cpp",
		Command:         "mkdir -p $out_dir && $xsdc $in -p $package_name -o $out_dir -c $args",
		Description:     "XSDC_CPP $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// XSDC Java codegen and srcjar packaging
	if err := g.nw.Rule(ninja.Rule{
		Name:            "xsdc_java",
		Command:         "rm -rf $out_dir && mkdir -p $out_dir && $xsdc $in -p $package_name -o $out_dir -j $args && $jar cf $out -C $out_dir .",
		Description:     "XSDC_JAVA $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// XSD schema copy
	if err := g.nw.Rule(ninja.Rule{
		Name:          "xsd_copy",
		Command:       "cp -f $in $out",
		Description:   "COPY_XSD $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Linker config binary protobuf compiler
	if err := g.nw.Rule(ninja.Rule{
		Name:          "conv_linker_config",
		Command:       "$conv_linker_config proto -s $in -o $out",
		Description:   "CONV_LINKER_CONFIG $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// XML schema validation (XSD)
	if err := g.nw.Rule(ninja.Rule{
		Name:          "xmllint_xsd",
		Command:       "$xmllint --schema $schema $in > /dev/null && cp -f $in $out",
		Description:   "XMLLINT_XSD $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// XML DTD validation
	if err := g.nw.Rule(ninja.Rule{
		Name:          "xmllint_dtd",
		Command:       "$xmllint --dtdvalid $dtd $in > /dev/null && cp -f $in $out",
		Description:   "XMLLINT_DTD $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Boot image generation (mkbootimg)
	if err := g.nw.Rule(ninja.Rule{
		Name:            "mkbootimg",
		Command:         "$mkbootimg $args -o $out",
		Description:     "MKBOOTIMG $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Android Verified Boot vbmeta image (avbtool)
	if err := g.nw.Rule(ninja.Rule{
		Name:            "avbtool_vbmeta",
		Command:         "$avbtool make_vbmeta_image $args --output $out",
		Description:     "AVBTOOL_VBMETA $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Dynamic partition super image (lpmake)
	if err := g.nw.Rule(ninja.Rule{
		Name:            "lpmake",
		Command:         "$lpmake $args --output $out",
		Description:     "LPMAKE $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Platform compatibility config
	if err := g.nw.Rule(ninja.Rule{
		Name:          "process_compat_config",
		Command:       "$process_compat_config $args -o $out",
		Description:   "PROCESS_COMPAT_CONFIG $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Java system modules image generation (jlink)
	if err := g.nw.Rule(ninja.Rule{
		Name:            "system_modules_jlink",
		Command:         "rm -rf $out && jlink --module-path $module_path --add-modules $add_modules --output $out",
		Description:     "JLINK $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Rust / Cargo compilation
	if err := g.nw.Rule(ninja.Rule{
		Name:            "cargo_build",
		Command:         "bash -c \"$cmd\"",
		Description:     "CARGO_BUILD $out",
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Rust bindgen
	if err := g.nw.Rule(ninja.Rule{
		Name:            "rust_bindgen",
		Command:         "$bindgen $in -o $out $bindgen_flags -- $cflags",
		Description:     "BINDGEN $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// AIDL C++ codegen
	if err := g.nw.Rule(ninja.Rule{
		Name:          "aidl_cpp",
		Command:       "mkdir -p $header_dir $out_dir out && $aidl --lang=cpp $optional_flags -h $header_dir -o $out_dir $imports $in",
		Description:   "AIDL_CPP $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// AIDL NDK codegen
	if err := g.nw.Rule(ninja.Rule{
		Name:          "aidl_ndk",
		Command:       "mkdir -p $header_dir $out_dir out && $aidl --lang=ndk $optional_flags -h $header_dir -o $out_dir $imports $in",
		Description:   "AIDL_NDK $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// AIDL Java codegen & compilation
	aidlJavaVer := "17"
	if g.opts.JavaVersion != "" {
		aidlJavaVer = normalizeJavaVersion(g.opts.JavaVersion)
	}
	if err := g.nw.Rule(ninja.Rule{
		Name:            "aidl_java",
		Command:         "bash -c 'rm -rf $out_dir && mkdir -p $out_dir/src $out_dir/classes && $aidl --lang=java $optional_flags -o $out_dir/src $imports $in && jfs=$$(find $out_dir/src -name \"*.java\") && if [ -n \"$$jfs\" ]; then javac -encoding UTF-8 -source " + aidlJavaVer + " -target " + aidlJavaVer + " -Xlint:-options -d $out_dir/classes $classpath $$jfs; fi && $jar cf $out -C $out_dir/classes .'",
		Description:     "AIDL_JAVA $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Merge Zips (for Java libraries merging static_libs or aggregation libraries)
	if err := g.nw.Rule(ninja.Rule{
		Name:            "merge_zips",
		Command:         "bash -c 'mkdir -p $$(dirname $out) && MZ=$$(which merge_zips 2>/dev/null || echo prebuilts/build-tools/linux-x86/bin/merge_zips) && if [ -s ${out}.rsp ]; then $$MZ -j -ignore-duplicates $out @${out}.rsp; else rm -rf ${out}.tmp && mkdir -p ${out}.tmp && $jar cf $out -C ${out}.tmp . && rm -rf ${out}.tmp; fi'",
		Description:     "MERGE_ZIPS $out",
		RspFile:         "${out}.rsp",
		RspContent:      "$in",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Jarjar repackaging rule
	if err := g.nw.Rule(ninja.Rule{
		Name:            "jarjar_process",
		Command:         "bash -c 'mkdir -p $$(dirname $out) && JJ=$$(which jarjar 2>/dev/null || echo $top/prebuilts/host/external/jarjar/lib/jarjar.jar) && if [[ \"$$JJ\" == *.jar ]]; then java -jar $$JJ process $rules $in $out; else $$JJ process $rules $in $out; fi'",
		Description:     "JARJAR $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// AIDL Rust codegen
	if err := g.nw.Rule(ninja.Rule{
		Name:          "aidl_rust",
		Command:       "mkdir -p $out_dir && $aidl --lang=rust $optional_flags -a -o $out_dir $imports $in",
		Description:   "AIDL_RUST $out",
		RestatContent: g.opts.Siso,
	}); err != nil {
		return err
	}

	// AIDL Batch Java codegen (uses rspfile + xargs to prevent ARG_MAX overflow)
	if err := g.nw.Rule(ninja.Rule{
		Name:            "aidl_batch_compile",
		Command:         "bash -c \"rm -rf $out_dir && mkdir -p $out_dir && xargs -r -n 100 $aidl --lang=java -o $out_dir $imports < ${out}.rsp && touch $out\"",
		Description:     "AIDL_BATCH $out",
		RspFile:         "${out}.rsp",
		RspContent:      "$in",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Aconfig Java codegen
	if err := g.nw.Rule(ninja.Rule{
		Name:            "aconfig_java",
		Command:         "bash -c \"mkdir -p $cache_dir $gen_dir && aconfig create-cache --package $pkg $decl_flags --cache $out_cache && rm -rf $gen_dir && mkdir -p $gen_dir && aconfig create-java-lib --cache $out_cache --out $gen_dir && $jar cf $out -C $gen_dir .\"",
		Description:     "ACONFIG_JAVA $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Aconfig Java class compilation & jar packaging
	if err := g.nw.Rule(ninja.Rule{
		Name:            "aconfig_compile_java",
		Command:         "bash -c \"$cmd\"",
		Description:     "ACONFIG_JAVAC $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	// Metalava stubs generation
	if err := g.nw.Rule(ninja.Rule{
		Name:            "metalava_stubs",
		Command:         "bash -c \"$cmd\"",
		Description:     "METALAVA_STUBS $out",
		RestatContent:   g.opts.Siso,
		SandboxDisabled: g.opts.Siso,
	}); err != nil {
		return err
	}

	return nil
}

func (g *Generator) objDir(moduleName string) string {
	return filepath.Join(g.opts.OutDir, "obj", moduleName)
}

func (g *Generator) binDir() string {
	return filepath.Join(g.opts.OutDir, "bin")
}

// archLibSub maps a target architecture to its library subdirectory name:
// lib64, lib, or libx32 (x32 ABI, ILP32 on x86-64, follows the glibc multilib
// layout). Single source of truth for libDir() and the prefix rpath location.
func archLibSub(arch string) string {
	switch {
	case arch == "x32":
		return "libx32"
	case strings.Contains(arch, "64"):
		return "lib64"
	default:
		return "lib"
	}
}

func (g *Generator) libDir() string {
	return filepath.Join(g.opts.OutDir, archLibSub(g.opts.TargetArch))
}

// prefixMode reports whether -prefix selected a runtime install prefix whose
// libsub receives rpath flags on link edges. Relative mode ("" default, "."
// or "/") keeps the exact pre--prefix behavior (no rpath flags) instead.
// prebuiltLibDirs splits PrebuiltLibDir using the OS path list separator (':' on Linux).
func (g *Generator) prebuiltLibDirs() []string {
	if g.opts.PrebuiltLibDir == "" {
		return nil
	}
	var dirs []string
	for _, d := range filepath.SplitList(g.opts.PrebuiltLibDir) {
		d = strings.TrimSpace(d)
		if d != "" {
			dirs = append(dirs, filepath.Clean(d))
		}
	}
	return dedup(dirs)
}

// depIncludeRoots returns existing <dep>/include directories across DepRoots.
func (g *Generator) depIncludeRoots() []string {
	var roots []string
	for _, dep := range g.opts.DepRoots {
		if dep == "" {
			continue
		}
		inc := filepath.Join(dep, "include")
		if fi, err := os.Stat(inc); err == nil && fi.IsDir() {
			roots = append(roots, inc)
		}
	}
	return dedup(roots)
}

// depLibDirs returns existing library directories (<dep>/<archLibSub>, lib64, lib) across DepRoots.
func (g *Generator) depLibDirs() []string {
	var dirs []string
	subs := dedup([]string{archLibSub(g.opts.TargetArch), "lib64", "lib"})
	for _, dep := range g.opts.DepRoots {
		if dep == "" {
			continue
		}
		for _, sub := range subs {
			cand := filepath.Join(dep, sub)
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				dirs = append(dirs, cand)
			}
		}
	}
	return dedup(dirs)
}

// platformCxxIncludeDirs discovers authentic platform libc++ header roots
// (<root>/include/c++/v1 or <root>/usr/include/c++/v1) for non-NDK target C++ builds.
func (g *Generator) platformCxxIncludeDirs() []string {
	var dirs []string
	checkRoot := func(root string) {
		if root == "" {
			return
		}
		for _, rel := range []string{
			filepath.Join("include", "c++", "v1"),
			filepath.Join("usr", "include", "c++", "v1"),
		} {
			cand := filepath.Join(root, rel)
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				dirs = append(dirs, cand)
			}
		}
	}
	checkRoot(g.opts.SysrootDir)
	for _, libDir := range g.prebuiltLibDirs() {
		checkRoot(libDir)
		checkRoot(filepath.Dir(libDir))
	}
	for _, dep := range g.opts.DepRoots {
		checkRoot(dep)
	}
	var modNames []string
	for name := range g.moduleMap {
		modNames = append(modNames, name)
	}
	sort.Strings(modNames)
	cxxSuffix := filepath.Join("c++", "v1")
	for _, name := range modNames {
		mod := g.moduleMap[name]
		for _, inc := range mod.GetAllStringList("export_include_dirs") {
			p := filepath.Clean(inc)
			if p != cxxSuffix && !strings.HasSuffix(p, string(filepath.Separator)+cxxSuffix) {
				continue
			}
			if !filepath.IsAbs(p) && mod.Dir != "" && mod.Dir != "." {
				p = filepath.Join(mod.Dir, p)
			}
			if fi, err := os.Stat(p); err == nil && fi.IsDir() {
				dirs = append(dirs, p)
			}
		}
	}
	return dedup(dirs)
}

// extraPrebuiltIncludeRoots returns include roots derived from the configured
// prebuilt library directories and dependency roots, replacing the old hardcoded merged-root lookup.
func (g *Generator) extraPrebuiltIncludeRoots() []string {
	var roots []string
	for _, libDir := range g.prebuiltLibDirs() {
		for _, cand := range []string{
			filepath.Join(libDir, "include"),
			filepath.Join(filepath.Dir(libDir), "include"),
		} {
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				roots = append(roots, cand)
			}
		}
	}
	roots = append(roots, g.depIncludeRoots()...)
	return dedup(roots)
}

// apexShareRoots returns the directories that can hold a dependency's share or
// javalib payload, derived from the sysroot, prebuilt lib dirs, and dependency roots.
func (g *Generator) apexShareRoots() []string {
	var roots []string
	if g.opts.SysrootDir != "" {
		roots = append(roots, g.opts.SysrootDir, filepath.Join(g.opts.SysrootDir, "share"))
	}
	for _, libDir := range g.prebuiltLibDirs() {
		roots = append(roots,
			libDir,
			filepath.Join(filepath.Dir(libDir), "share"),
		)
	}
	for _, dep := range g.opts.DepRoots {
		if dep != "" {
			roots = append(roots, dep, filepath.Join(dep, "share"))
		}
	}
	return dedup(roots)
}

// frameworkJarCandidates lists framework.jar locations under the configured
// sysroot, prebuilt lib dirs, and dependency roots.
func (g *Generator) frameworkJarCandidates() []string {
	var cands []string
	add := func(root string) {
		cands = append(cands,
			filepath.Join(root, "share", "framework", "framework.jar"),
			filepath.Join(root, "javalib", "framework.jar"),
		)
	}
	if g.opts.SysrootDir != "" {
		add(g.opts.SysrootDir)
	}
	for _, libDir := range g.prebuiltLibDirs() {
		add(filepath.Dir(libDir))
		add(libDir)
	}
	for _, dep := range g.opts.DepRoots {
		if dep != "" {
			add(dep)
		}
	}
	return dedup(cands)
}

// isVndkSnapshotPath reports whether p points inside a VNDK snapshot. The
// marker has to be a whole path segment ("vndk", "vndk-sp", "vndk-core"),
// otherwise a module directory such as include/vndksupport matches the bare
// substring and its headers get dropped as if they were snapshots.
func isVndkSnapshotPath(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == "vndk" || strings.HasPrefix(seg, "vndk-") {
			return true
		}
	}
	return false
}

// isApexScopedPath reports whether p lives in an APEX mount: either the system
// merged root or a per-user scope below /.apex/mnt.
func isApexScopedPath(p string) bool {
	return strings.Contains(p, "/apex/") || strings.Contains(p, "/.apex/")
}

// isDepOrApexScopedPath reports whether flag/path p resolves inside an APEX
// mount, configured SysrootDir, or DEPENDENCY_PATH mount root.
func (g *Generator) isDepOrApexScopedPath(p string) bool {
	if isApexScopedPath(p) {
		return true
	}
	trimmed := strings.TrimPrefix(p, "-isystem")
	trimmed = strings.TrimPrefix(trimmed, "-idirafter")
	trimmed = strings.TrimPrefix(trimmed, "-I")
	trimmed = filepath.Clean(strings.TrimSpace(trimmed))
	if trimmed == "" || trimmed == "." {
		return false
	}
	hasPrefixRoot := func(root string) bool {
		if root == "" {
			return false
		}
		cleanRoot := filepath.Clean(root)
		return trimmed == cleanRoot || strings.HasPrefix(trimmed, cleanRoot+string(filepath.Separator))
	}
	if hasPrefixRoot(g.opts.SysrootDir) {
		return true
	}
	for _, dep := range g.opts.DepRoots {
		if hasPrefixRoot(dep) {
			return true
		}
	}
	return false
}

func (g *Generator) prefixMode() bool {
	p := g.opts.Prefix
	return p != "" && p != "." && p != "/"
}

// prefixLibSub returns the library subdirectory under the prefix
// (lib64/lib/libx32 by target arch).
func (g *Generator) prefixLibSub() string {
	return archLibSub(g.opts.TargetArch)
}

// archCodegenFlags returns ABI-selection flags for the target architecture.
// NDK wrapper compilers already encode the triple in their name, so this only
// covers ABIs plain host compilers cannot infer from the target: x32 (-mx32).
func (g *Generator) archCodegenFlags() []string {
	if g.opts.TargetArch == "x32" {
		return []string{"-mx32"}
	}
	return nil
}

// plainCompilerUsesDefaultTarget reports whether the configured compiler
// targets its build host by default (plain clang/gcc) as opposed to NDK
// wrapper compilers (aarch64-linux-android34-clang) that already encode the
// Android target triple in their name.
func (g *Generator) plainCompilerUsesDefaultTarget() bool {
	cc := filepath.Base(g.opts.ClangPath)
	triple := g.opts.TargetTriple
	if triple == "" && g.opts.TargetArch != "" {
		triple = ndk.ArchitectureToTriple(g.opts.TargetArch)
	}
	if triple == "" {
		triple = "-linux-android"
	}
	if strings.Contains(cc, "-linux-android") || strings.Contains(cc, triple) {
		return false
	}
	return true
}

// crossTargetFlags returns the target-selection flags (-target <triple>,
// --sysroot=<dir>) that must be passed explicitly to plain compilers in
// target mode. NDK wrappers resolve these themselves, so nothing is injected
// for them. This is what makes plain `clang` on arm64 servers (or Termux on
// a device) cross-target Android correctly instead of compiling for the
// build host.
func (g *Generator) crossTargetFlags() []string {
	if g.opts.IsHost {
		return nil
	}
	triple := g.opts.TargetTriple
	if triple == "" && g.opts.TargetArch != "" {
		triple = ndk.ArchitectureToTriple(g.opts.TargetArch)
	}
	if triple == "" {
		triple = "aarch64-linux-android"
	}
	if !g.plainCompilerUsesDefaultTarget() {
		return nil
	}
	// Single-token forms survive shellJoin's bare-flag-prefix filter and
	// dedup as opaque strings; clang/gcc accept both --target= / --sysroot=.
	baseTriple := strings.TrimRight(triple, "0123456789")
	if g.opts.APILevel > 0 {
		triple = fmt.Sprintf("%s%d", baseTriple, g.opts.APILevel)
	}
	flags := []string{"--target=" + triple}
	if g.opts.SysrootDir != "" {
		flags = append(flags, "--sysroot="+g.opts.SysrootDir)
	}
	flags = append(flags, "-Wno-unknown-warning-option", "-Wno-vla-cxx-extension", "-Wno-vla")
	return flags
}

// resolveCurrentAndroidJarForModule locates the platform SDK android.jar matching the module's sdk_version scope.
func (g *Generator) resolveCurrentAndroidJarForModule(mod *eval.EvaluatedModule) string {
	if g.opts.AndroidJarPath != "" {
		if fi, err := os.Stat(g.opts.AndroidJarPath); err == nil && !fi.IsDir() {
			return g.opts.AndroidJarPath
		}
	}

	targetApi := g.opts.APILevel
	if targetApi <= 0 {
		targetApi = 34
	}

	sdkVer := ""
	if mod != nil {
		sdkVer = mod.GetString("sdk_version")
	}

	if g.opts.TopDir != "" {
		var scopeSubdir string
		if sdkVer == "core_platform" || strings.Contains(sdkVer, "module_") {
			scopeSubdir = "module-lib"
		} else if strings.Contains(sdkVer, "system_") {
			scopeSubdir = "system"
		} else if strings.Contains(sdkVer, "test_") {
			scopeSubdir = "test"
		}

		if scopeSubdir != "" {
			candList := []string{
				filepath.Join(g.opts.TopDir, "prebuilts/sdk", fmt.Sprintf("%d", targetApi), scopeSubdir, "android.jar"),
				filepath.Join(g.opts.TopDir, "prebuilts/sdk/current", scopeSubdir, "android.jar"),
			}
			for _, cand := range candList {
				if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
					return cand
				}
			}
		}
	}

	return g.resolveCurrentAndroidJar()
}

// resolveCurrentAndroidJar locates the platform SDK android.jar matching APILevel or best available.
func (g *Generator) resolveCurrentAndroidJar() string {
	if g.opts.AndroidJarPath != "" {
		if fi, err := os.Stat(g.opts.AndroidJarPath); err == nil && !fi.IsDir() {
			return g.opts.AndroidJarPath
		}
	}

	targetApi := g.opts.APILevel
	if targetApi <= 0 {
		targetApi = 34
	}

	// 1. Check in-tree prebuilts/sdk/<targetApi>/public/android.jar first
	if g.opts.TopDir != "" {
		treeExact := filepath.Join(g.opts.TopDir, "prebuilts/sdk", fmt.Sprintf("%d", targetApi), "public/android.jar")
		if fi, err := os.Stat(treeExact); err == nil && !fi.IsDir() {
			return treeExact
		}
	}
	cwdExact := filepath.Join("prebuilts/sdk", fmt.Sprintf("%d", targetApi), "public/android.jar")
	if fi, err := os.Stat(cwdExact); err == nil && !fi.IsDir() {
		return cwdExact
	}

	homeDir, _ := os.UserHomeDir()
	candidates := []string{
		os.Getenv("ANDROID_SDK"),
		os.Getenv("ANDROID_HOME"),
		"/opt/android-sdk",
		filepath.Join(homeDir, "Android/Sdk"),
	}

	// 2. Look for <SDK>/platforms/android-<version>/android.jar
	for _, sdk := range candidates {
		if sdk == "" {
			continue
		}
		// Exact match: platforms/android-<targetApi>/android.jar or platforms/android-<targetApi>.0/android.jar
		exact := filepath.Join(sdk, "platforms", fmt.Sprintf("android-%d", targetApi), "android.jar")
		if fi, err := os.Stat(exact); err == nil && !fi.IsDir() {
			return exact
		}
		exactDot := filepath.Join(sdk, "platforms", fmt.Sprintf("android-%d.0", targetApi), "android.jar")
		if fi, err := os.Stat(exactDot); err == nil && !fi.IsDir() {
			return exactDot
		}

		// Search available platforms
		platformsDir := filepath.Join(sdk, "platforms")
		if entries, err := os.ReadDir(platformsDir); err == nil {
			var bestJar string
			bestDiff := 9999
			for _, e := range entries {
				name := e.Name()
				if !strings.HasPrefix(name, "android-") {
					continue
				}
				jarPath := filepath.Join(platformsDir, name, "android.jar")
				if fi, err := os.Stat(jarPath); err != nil || fi.IsDir() {
					continue
				}
				verStr := strings.TrimPrefix(name, "android-")
				if idx := strings.Index(verStr, "."); idx != -1 {
					verStr = verStr[:idx]
				}
				var verNum int
				if n, err := fmt.Sscanf(verStr, "%d", &verNum); err == nil && n == 1 {
					diff := targetApi - verNum
					if diff < 0 {
						diff = -diff + 100 // Prefer <= targetApi if possible
					}
					if diff < bestDiff {
						bestDiff = diff
						bestJar = jarPath
					}
				} else if bestJar == "" {
					bestJar = jarPath
				}
			}
			if bestJar != "" {
				return bestJar
			}
		}
	}

	// 3. In-tree prebuilts/sdk/current/public/android.jar
	if g.opts.TopDir != "" {
		treeJar := filepath.Join(g.opts.TopDir, "prebuilts/sdk/current/public/android.jar")
		if fi, err := os.Stat(treeJar); err == nil && !fi.IsDir() {
			return treeJar
		}
	}
	cwdCurrent := filepath.Join("prebuilts/sdk/current/public/android.jar")
	if fi, err := os.Stat(cwdCurrent); err == nil && !fi.IsDir() {
		return cwdCurrent
	}

	// 3. Fallback: <SDK>/android.jar if present
	for _, sdk := range candidates {
		if sdk == "" {
			continue
		}
		p := filepath.Join(sdk, "android.jar")
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}

	return filepath.Join("/opt/android-sdk/platforms", fmt.Sprintf("android-%d", targetApi), "android.jar")
}

// resolveFrameworkAidl locates the platform SDK framework.aidl matching APILevel or best available.
func (g *Generator) resolveFrameworkAidl() string {
	targetApi := g.opts.APILevel
	if targetApi <= 0 {
		targetApi = 34
	}

	// 1. Check in-tree prebuilts/sdk/<targetApi>/public/framework.aidl first
	if g.opts.TopDir != "" {
		treeExact := filepath.Join(g.opts.TopDir, "prebuilts/sdk", fmt.Sprintf("%d", targetApi), "public/framework.aidl")
		if fi, err := os.Stat(treeExact); err == nil && !fi.IsDir() {
			return treeExact
		}
		treeCurrent := filepath.Join(g.opts.TopDir, "prebuilts/sdk/current/public/framework.aidl")
		if fi, err := os.Stat(treeCurrent); err == nil && !fi.IsDir() {
			return treeCurrent
		}
	}
	cwdExact := filepath.Join("prebuilts/sdk", fmt.Sprintf("%d", targetApi), "public/framework.aidl")
	if fi, err := os.Stat(cwdExact); err == nil && !fi.IsDir() {
		return cwdExact
	}
	cwdCurrent := filepath.Join("prebuilts/sdk/current/public/framework.aidl")
	if fi, err := os.Stat(cwdCurrent); err == nil && !fi.IsDir() {
		return cwdCurrent
	}

	// 2. Check Android SDK platforms directory
	homeDir, _ := os.UserHomeDir()
	candidates := []string{
		os.Getenv("ANDROID_SDK"),
		os.Getenv("ANDROID_HOME"),
		"/opt/android-sdk",
		filepath.Join(homeDir, "Android/Sdk"),
	}

	for _, sdk := range candidates {
		if sdk == "" {
			continue
		}
		exact := filepath.Join(sdk, "platforms", fmt.Sprintf("android-%d", targetApi), "framework.aidl")
		if fi, err := os.Stat(exact); err == nil && !fi.IsDir() {
			return exact
		}
		exactDot := filepath.Join(sdk, "platforms", fmt.Sprintf("android-%d.0", targetApi), "framework.aidl")
		if fi, err := os.Stat(exactDot); err == nil && !fi.IsDir() {
			return exactDot
		}

		platformsDir := filepath.Join(sdk, "platforms")
		if entries, err := os.ReadDir(platformsDir); err == nil {
			for _, e := range entries {
				name := e.Name()
				if !strings.HasPrefix(name, "android-") {
					continue
				}
				aidlPath := filepath.Join(platformsDir, name, "framework.aidl")
				if fi, err := os.Stat(aidlPath); err == nil && !fi.IsDir() {
					return aidlPath
				}
			}
		}
	}

	return ""
}

func (g *Generator) isHostModule(mod *eval.EvaluatedModule) bool {
	return g.opts.IsHost || (mod != nil && mod.IsHostOnly())
}

func (g *Generator) findPrebuiltHostTool(name string) string {
	// 1. If -top supplied, prioritize in-tree prebuilt shadows over PATH
	if g.opts.TopDir != "" {
		hostPatterns := []string{
			filepath.Join(g.opts.TopDir, "prebuilts", "build-tools", "linux-x86", "bin", name),
			filepath.Join(g.opts.TopDir, "prebuilts", "build-tools", "path", "linux-x86", name),
			filepath.Join(g.opts.TopDir, "prebuilts", "host", "*", "bin", name),
			filepath.Join(g.opts.TopDir, "prebuilts", "external", "*", "host", "bin", name),
			filepath.Join(g.opts.TopDir, "prebuilts", "build-tools", "*", "bin", name),
			filepath.Join(g.opts.TopDir, "out", "host", "linux-x86", "bin", name),
		}
		for _, pat := range hostPatterns {
			if matches, err := filepath.Glob(pat); err == nil && len(matches) > 0 {
				for _, m := range matches {
					if strings.Contains(m, "darwin") {
						continue
					}
					if fi, err := os.Stat(m); err == nil && !fi.IsDir() {
						return m
					}
				}
			}
		}
	}

	// 2. Next find command from PATH
	if p, err := exec.LookPath(name); err == nil && p != "" {
		return p
	}

	return ""
}

// resolveTool locates the executable or output path for a named tool/module.
func (g *Generator) resolveTool(name string) string {
	// 1. If -top supplied, prioritize in-tree prebuilt shadows over PATH
	if g.opts.TopDir != "" {
		if prebuilt := g.findPrebuiltHostTool(name); prebuilt != "" {
			return prebuilt
		}
	}

	// 2. Next find command from PATH
	if p, err := exec.LookPath(name); err == nil && p != "" {
		return p
	}

	// 3. Check authentic prebuilt shadows (if not already checked)
	if prebuilt := g.findPrebuiltHostTool(name); prebuilt != "" {
		return prebuilt
	}

	// 2. Check if tool module outputs were already recorded
	if targets, ok := g.moduleOutputs[name]; ok && len(targets) > 0 {
		return targets[0]
	}

	// 3. Check if the module is in moduleMap
	if mod, ok := g.moduleMap[name]; ok {
		switch mod.Type {
		case "sh_binary", "sh_binary_host":
			src := mod.GetString("src")
			filename := mod.GetString("filename")
			if filename == "" {
				filename = filepath.Base(src)
			}
			return filepath.Join(g.binDir(), filename)
		case "cc_binary", "cc_binary_host":
			return filepath.Join(g.binDir(), mod.Name)
		case "python_binary", "python_binary_host", "python_test_host":
			return filepath.Join(g.binDir(), mod.Name)
		}
	}

	// 3. Check if name is a file in the workspace
	if g.opts.BpDir != "" {
		p := filepath.Join(g.opts.BpDir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if _, err := os.Stat(name); err == nil {
		return name
	}

	// 4. Default: tool available in PATH or host environment
	return name
}

// ResolveSrcs expands filegroup/genrule/gensrcs references and filters out exclude_srcs.
func (g *Generator) ResolveSrcs(mod *eval.EvaluatedModule) []string {
	rawSrcs := mod.GetStringList("srcs")
	rawSrcs = append(rawSrcs, mod.GetStringList("generated_sources")...)
	rawSrcs = append(rawSrcs, mod.GetStringList("common_srcs")...)
	if len(rawSrcs) == 0 {
		return nil
	}

	var expanded []string
	for _, s := range rawSrcs {
		if strings.HasPrefix(s, ":") || strings.HasPrefix(s, "//") {
			for _, ref := range g.resolveReference(s) {
				expanded = append(expanded, g.expandGlob(ref)...)
			}
		} else if outs, ok := g.moduleOutputs[s]; ok {
			expanded = append(expanded, outs...)
		} else if s == "current_android_jar" || s == "system_android_jar" {
			expanded = append(expanded, g.resolveCurrentAndroidJar())
		} else {
			srcPath := s
			outDir := g.opts.OutDir
			if outDir == "" {
				outDir = "out"
			}
			if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(s) && !strings.HasPrefix(s, outDir+"/") && s != outDir {
				srcPath = filepath.Clean(filepath.Join(mod.Dir, s))
			}
			expanded = append(expanded, g.expandGlob(srcPath)...)
		}
	}

	rawExcludes := mod.GetStringList("exclude_srcs")
	if len(rawExcludes) > 0 {
		var excludeList []string
		for _, ex := range rawExcludes {
			if strings.HasPrefix(ex, ":") || strings.HasPrefix(ex, "//") {
				excludeList = append(excludeList, g.resolveReference(ex)...)
			} else {
				excludeList = append(excludeList, ex)
			}
		}
		expanded = filterExcludeSrcs(expanded, excludeList, mod.Dir)
	}

	return dedup(expanded)
}

func (g *Generator) expandGlob(pattern string) []string {
	if !strings.ContainsAny(pattern, "*?[") {
		return []string{pattern}
	}

	baseDir := g.opts.BpDir
	if baseDir == "" {
		baseDir = "."
	}

	// Determine static prefix directory to avoid walking unnecessary trees
	staticPrefix := ""
	parts := strings.Split(pattern, "/")
	var globParts []string
	foundGlob := false
	for _, p := range parts {
		if !foundGlob && !strings.ContainsAny(p, "*?[") {
			staticPrefix = filepath.Join(staticPrefix, p)
		} else {
			foundGlob = true
			globParts = append(globParts, p)
		}
	}

	walkRoot := filepath.Join(baseDir, staticPrefix)
	if _, err := os.Stat(walkRoot); err != nil {
		return nil
	}

	// Convert glob pattern to regexp
	regexStr := globToRegex(pattern)
	re, err := regexp.Compile("^" + regexStr + "$")
	if err != nil {
		return nil
	}

	var matches []string
	_ = filepath.Walk(walkRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(baseDir, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if re.MatchString(rel) {
			matches = append(matches, rel)
		}
		return nil
	})

	if len(matches) == 0 {
		return nil
	}
	sort.Strings(matches)
	return matches
}

func globToRegex(glob string) string {
	var sb strings.Builder
	i := 0
	for i < len(glob) {
		c := glob[i]
		switch c {
		case '*':
			if i+1 < len(glob) && glob[i+1] == '*' {
				if i+2 < len(glob) && glob[i+2] == '/' {
					sb.WriteString("(?:.*/)?")
					i += 3
					continue
				}
				sb.WriteString(".*")
				i += 2
				continue
			}
			sb.WriteString("[^/]*")
			i++
		case '?':
			sb.WriteString("[^/]")
			i++
		case '.', '+', '(', ')', '|', '^', '$', '[', ']', '{', '}', '\\':
			sb.WriteByte('\\')
			sb.WriteByte(c)
			i++
		default:
			sb.WriteByte(c)
			i++
		}
	}
	return sb.String()
}

func filterExcludeSrcs(srcs []string, excludeList []string, modDir string) []string {
	if len(excludeList) == 0 || len(srcs) == 0 {
		return srcs
	}
	var filtered []string
	for _, s := range srcs {
		excluded := false
		for _, ex := range excludeList {
			exPath := ex
			if modDir != "" && modDir != "." && !filepath.IsAbs(ex) {
				exPath = filepath.Clean(filepath.Join(modDir, ex))
			}
			if matchesExclude(ex, s) || matchesExclude(exPath, s) {
				excluded = true
				break
			}
		}
		if !excluded {
			filtered = append(filtered, s)
		}
	}
	return filtered
}

func matchesExclude(pattern, target string) bool {
	pattern = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(pattern)), "./")
	target = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(target)), "./")

	if pattern == target {
		return true
	}
	// Check basename match if pattern is a bare filename without slashes
	if !strings.Contains(pattern, "/") && !strings.ContainsAny(pattern, "*?[") {
		if pattern == filepath.Base(target) {
			return true
		}
	}

	// If pattern contains glob wildcards
	if strings.ContainsAny(pattern, "*?[") {
		regexStr := globToRegex(pattern)
		if re, err := regexp.Compile("^" + regexStr + "$"); err == nil {
			if re.MatchString(target) {
				return true
			}
			if !strings.Contains(pattern, "/") && re.MatchString(filepath.Base(target)) {
				return true
			}
		}
	}

	return false
}

func (g *Generator) generateInstallSymlink(mod *eval.EvaluatedModule) ([]string, error) {
	installedLoc := mod.GetString("installed_location")
	symlinkTarget := mod.GetString("symlink_target")
	if installedLoc == "" || symlinkTarget == "" {
		return nil, nil
	}
	outPath := filepath.Join(g.opts.OutDir, installedLoc)
	err := g.nw.Build(ninja.BuildEdge{
		Outputs: []string{outPath},
		Rule:    "symlink",
		Variables: map[string]string{
			"symlink_target": symlinkTarget,
		},
	})
	if err != nil {
		return nil, err
	}
	return []string{outPath}, nil
}

func (g *Generator) generateFilesystem(mod *eval.EvaluatedModule) ([]string, error) {
	rawSymlinks, ok := mod.Properties["symlinks"].([]interface{})
	if !ok || len(rawSymlinks) == 0 {
		return nil, nil
	}
	var targets []string
	for _, raw := range rawSymlinks {
		item, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		target, _ := item["target"].(string)
		name, _ := item["name"].(string)
		if target == "" || name == "" {
			continue
		}
		outPath := filepath.Join(g.opts.OutDir, name)
		err := g.nw.Build(ninja.BuildEdge{
			Outputs: []string{outPath},
			Rule:    "symlink",
			Variables: map[string]string{
				"symlink_target": target,
			},
		})
		if err != nil {
			return nil, err
		}
		targets = append(targets, outPath)
	}
	return targets, nil
}

func cleanModuleName(name string) string {
	clean := strings.TrimSuffix(name, ".jar")
	if idx := strings.LastIndex(clean, ":"); idx != -1 {
		clean = clean[idx+1:]
	}
	return clean
}

// IsTransitiveInputOf checks whether candidate is a direct or indirect dependency of rootModuleName.
func (g *Generator) IsTransitiveInputOf(candidate, rootModuleName string, visited map[string]bool) bool {
	candidate = cleanModuleName(candidate)
	rootModuleName = cleanModuleName(rootModuleName)
	if candidate == rootModuleName {
		return true
	}
	rootMod := g.moduleMap[rootModuleName]
	if rootMod == nil {
		return false
	}
	if visited[rootModuleName] {
		return false
	}
	visited[rootModuleName] = true

	var deps []string
	deps = append(deps, rootMod.GetStringList("defaults")...)
	deps = append(deps, rootMod.GetStringList("static_libs")...)
	deps = append(deps, rootMod.GetStringList("libs")...)
	deps = append(deps, rootMod.GetStringList("plugins")...)
	deps = append(deps, rootMod.GetStringList("exported_plugins")...)
	for _, src := range rootMod.GetStringList("srcs") {
		if strings.HasPrefix(src, ":") {
			deps = append(deps, strings.TrimPrefix(src, ":"))
		}
	}
	for _, d := range deps {
		cleanD := cleanModuleName(d)
		if cleanD == candidate {
			return true
		}
		if g.IsTransitiveInputOf(candidate, cleanD, visited) {
			return true
		}
	}
	return false
}
