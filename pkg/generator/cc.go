package generator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"bp2ninja/pkg/eval"
	"bp2ninja/pkg/ninja"
)

// shellJoin joins argv for interpolation into a ninja rule Command (run via
// /bin/sh): quote elements containing shell metacharacters. Ninja `$`
// escaping is handled by the writer; here we only protect sh syntax.
func shellJoin(args []string) string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		// These flags take a following value argument. A bare occurrence is
		// dangling only when it is the last token (an empty include dir would
		// otherwise swallow the next path); when a value follows, emit the
		// flag and its quoted value as a pair.
		switch a {
		case "-I", "-isystem", "-idirafter", "-iquote", "-include", "-include-pch",
			"-imacros", "-iprefix", "-iwithprefix", "-iwithprefixbefore",
			"-isysroot", "--sysroot", "-sysroot", "-target", "--target",
			"-MF", "-MQ", "-MT", "-Xclang", "-Xlinker", "-install_name",
			"-z":
			if i+1 >= len(args) || args[i+1] == "" {
				continue // dangling: nothing to attach
			}
			target := args[i+1]
			i++
			out = append(out, a)
			if strings.ContainsAny(target, " \t\n\"'><()$`&|;*?[]{}~#") {
				out = append(out, "'"+strings.ReplaceAll(target, "'", "'\\''")+"'")
			} else {
				out = append(out, target)
			}
			continue
		}
		handled := false
		for _, pfx := range []string{"-include ", "-isystem ", "-idirafter ", "-I ", "-imacros ", "-z "} {
			if strings.HasPrefix(a, pfx) {
				flag := strings.TrimSpace(pfx)
				target := strings.TrimSpace(strings.TrimPrefix(a, pfx))
				out = append(out, flag)
				if strings.ContainsAny(target, " \t\n\"'><()$`&|;*?[]{}~#") {
					out = append(out, "'"+strings.ReplaceAll(target, "'", "'\\''")+"'")
				} else {
					out = append(out, target)
				}
				handled = true
				break
			}
		}
		if handled {
			continue
		}
		if strings.ContainsAny(a, " \t\n\"'><()$`&|;*?[]{}~#") {
			out = append(out, "'"+strings.ReplaceAll(a, "'", "'\\''")+"'")
		} else {
			out = append(out, a)
		}
	}
	return strings.Join(out, " ")
}

func (g *Generator) generateCcBinary(mod *eval.EvaluatedModule) ([]string, error) {
	objs, err := g.compileCcSources(mod)
	if err != nil || len(objs) == 0 {
		return nil, err
	}

	binName := mod.GetString("stem")
	if binName == "" {
		binName = mod.Name
	}
	// Append multilib/architecture suffix (e.g. "64" from multilib.lib64.suffix for linker64)
	if suffix := mod.GetString("suffix"); suffix != "" && !strings.HasSuffix(binName, suffix) {
		binName += suffix
	}
	target := filepath.Join(g.binDir(), binName)
	ldflags, libs := g.resolveLinkerArgs(mod)

	// Bare-metal / self-relocating binary support (e.g. linker64)
	if mod.GetBool("nocrt") || mod.GetBool("no_default_compiler_flags") {
		ldflags = append(ldflags, "-nostdlib", "-nostartfiles")
	}
	if mod.GetBool("static_executable") || mod.GetBool("force_static_executable") {
		// Static-PIE / loader support:
		// Clang driver needs -static to create static executable.
		// However, bionic/linker uses -shared to overwrite (self-relocating PIE).
		// If -shared is in ldflags, do not pass -static as LLD/Clang will error.
		if !hasSharedFlag(ldflags) {
			ldflags = append(ldflags, "-static")
		}
	}
	ldflags = dedup(ldflags)

	vars := map[string]string{}
	if len(ldflags) > 0 {
		vars["ldflags"] = shellJoin(ldflags)
	}
	if len(libs) > 0 {
		vars["libs"] = shellJoin(libs)
	}

	implicits := g.collectLinkImplicits(mod)

	linkTarget := target
	prefix := mod.GetString("prefix_symbols")
	if prefix != "" {
		linkTarget = filepath.Join(g.opts.OutDir, "obj", binName+".unprefixed")
	}

	err = g.nw.Build(ninja.BuildEdge{
		Outputs:   []string{linkTarget},
		Rule:      "link_binary",
		Inputs:    objs,
		Implicits: implicits,
		Variables: vars,
	})
	if err != nil {
		return nil, err
	}

	if prefix != "" {
		err = g.nw.Build(ninja.BuildEdge{
			Outputs: []string{target},
			Rule:    "prefix_symbols",
			Inputs:  []string{linkTarget},
			Variables: map[string]string{
				"prefix": prefix,
			},
		})
		if err != nil {
			return nil, err
		}
	}

	targets := []string{target}

	if binName != mod.Name {
		aliasPath := filepath.Join(g.binDir(), mod.Name)
		err := g.nw.Build(ninja.BuildEdge{
			Outputs: []string{aliasPath},
			Rule:    "symlink",
			Inputs:  []string{target},
			Variables: map[string]string{
				"symlink_target": filepath.Base(target),
			},
		})
		if err != nil {
			return nil, err
		}
		targets = append(targets, aliasPath)
	}

	symlinks := mod.GetStringList("symlinks")
	if mod.GetBool("symlink_preferred_arch") {
		// e.g. "app_process64" -> stem "app_process"
		if strings.HasSuffix(binName, "64") {
			stem := strings.TrimSuffix(binName, "64")
			already := false
			for _, s := range symlinks {
				if s == stem {
					already = true
					break
				}
			}
			if !already {
				symlinks = append(symlinks, stem)
			}
		}
	}

	for _, s := range symlinks {
		if s == "" {
			continue
		}
		symPath := filepath.Join(g.binDir(), s)
		err := g.nw.Build(ninja.BuildEdge{
			Outputs: []string{symPath},
			Rule:    "symlink",
			Inputs:  []string{target},
			Variables: map[string]string{
				"symlink_target": filepath.Base(target),
			},
		})
		if err != nil {
			return nil, err
		}
		targets = append(targets, symPath)
	}

	return targets, nil
}

func cppProtoOutArg(mod *eval.EvaluatedModule, protoGenDir string) string {
	if protoProps := mod.GetMap("proto"); protoProps != nil {
		if t, _ := protoProps["type"].(string); t == "lite" {
			return "--cpp_out=lite:" + protoGenDir
		}
	}
	return "--cpp_out=" + protoGenDir
}

func (g *Generator) generateCcLibrary(mod *eval.EvaluatedModule) ([]string, error) {
	if mod.Type == "cc_library_headers" {
		// Header-only library: emit phony target for dependency references
		phonyTarget := filepath.Join(g.opts.OutDir, "headers", mod.Name)
		var genDeps []string
		genHeaders := append(mod.GetStringList("generated_headers"), mod.GetStringList("export_generated_headers")...)
		for _, gh := range genHeaders {
			if outs, ok := g.moduleOutputs[gh]; ok {
				genDeps = append(genDeps, outs...)
			} else if ghMod, ok := g.moduleMap[gh]; ok && ghMod.Type == "genrule" {
				for _, out := range ghMod.GetStringList("out") {
					genDeps = append(genDeps, filepath.Join(g.opts.OutDir, "gen", gh, out))
				}
			}
		}
		// If cc_library_headers has proto srcs, emit protoc rules
		protoGenDir := filepath.Join(g.opts.OutDir, "gen", mod.Name)
		for _, src := range g.ResolveSrcs(mod) {
			if strings.HasSuffix(src, ".proto") {
				pbRel := strings.TrimSuffix(src, ".proto")
				pbSrc := filepath.Join(protoGenDir, pbRel+".pb.cc")
				pbHdr := filepath.Join(protoGenDir, pbRel+".pb.h")
				genDeps = append(genDeps, pbHdr)
				g.protoHeaders[mod.Name] = append(g.protoHeaders[mod.Name], pbHdr)

				pbArgs := []string{cppProtoOutArg(mod, protoGenDir), "-I."}
				if mod.Dir != "" && mod.Dir != "." {
					pbArgs = append(pbArgs, "-I"+mod.Dir)
				}
				if protoProps := mod.GetMap("proto"); protoProps != nil {
					if linc, ok := protoProps["local_include_dirs"].([]interface{}); ok {
						for _, d := range linc {
							if s, ok := d.(string); ok {
								pDir := s
								if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(s) {
									pDir = filepath.Clean(filepath.Join(mod.Dir, s))
								}
								pbArgs = append(pbArgs, "-I"+pDir)
							}
						}
					}
					if rinc, ok := protoProps["include_dirs"].([]interface{}); ok {
						for _, d := range rinc {
							if s, ok := d.(string); ok {
								pbArgs = append(pbArgs, "-I"+s)
								if g.opts.TopDir != "" && g.opts.TopDir != "." && !filepath.IsAbs(s) {
									pbArgs = append(pbArgs, "-I"+filepath.Join(g.opts.TopDir, s))
								}
							}
						}
					}
				}
				pbArgs = append(pbArgs, src)
				if err := g.nw.Build(ninja.BuildEdge{
					Outputs: []string{pbSrc, pbHdr},
					Rule:    "protoc",
					Inputs:  []string{src},
					Variables: map[string]string{
						"protoc_args": shellJoin(pbArgs),
					},
				}); err != nil {
					return nil, err
				}
			}
		}
		err := g.nw.Build(ninja.BuildEdge{
			Outputs:   []string{phonyTarget},
			Rule:      "phony",
			Implicits: dedup(genDeps),
		})
		return []string{phonyTarget}, err
	}

	sharedMod := mod.WithVariant("shared")
	staticMod := mod.WithVariant("static")

	buildShared := (mod.Type == "cc_library" || mod.Type == "cc_library_shared" ||
		mod.Type == "cc_library_host" || mod.Type == "cc_library_host_shared" ||
		mod.Type == "art_cc_library") && sharedMod.IsEnabled()
	buildStatic := (mod.Type == "cc_library" || mod.Type == "cc_library_static" ||
		mod.Type == "cc_library_host" || mod.Type == "cc_library_host_static" ||
		mod.Type == "art_cc_library" || mod.Type == "art_cc_library_static") && staticMod.IsEnabled()

	if !buildShared && !buildStatic {
		return nil, nil
	}

	sharedSrcs := g.ResolveSrcs(sharedMod)
	staticSrcs := g.ResolveSrcs(staticMod)

	sameSrcs := slicesEqual(sharedSrcs, staticSrcs)
	sameCflags := slicesEqual(sharedMod.GetStringList("cflags"), staticMod.GetStringList("cflags"))

	var sharedObjs []string
	var staticObjs []string

	if buildShared && buildStatic && sameSrcs && sameCflags {
		// Sources and cflags are identical: compile once to out/obj/<mod.Name>/
		objs, err := g.compileCcSourcesWithSuffix(sharedMod, "")
		if err != nil {
			return nil, err
		}
		sharedObjs = objs
		staticObjs = objs
	} else {
		// Differentiated sources or flags (e.g. bionic libc) or single-variant:
		if buildShared {
			suffix := ""
			if buildStatic && (!sameSrcs || !sameCflags) {
				suffix = ".shared"
			}
			objs, err := g.compileCcSourcesWithSuffix(sharedMod, suffix)
			if err != nil {
				return nil, err
			}
			sharedObjs = objs
		}
		if buildStatic {
			suffix := ""
			if buildShared && (!sameSrcs || !sameCflags) {
				suffix = ".static"
			}
			objs, err := g.compileCcSourcesWithSuffix(staticMod, suffix)
			if err != nil {
				return nil, err
			}
			staticObjs = objs
		}
	}

	var targets []string

	libBaseName := mod.Name
	if !strings.HasPrefix(libBaseName, "lib") {
		libBaseName = "lib" + libBaseName
	}

	if buildShared {
		sharedTarget := filepath.Join(g.libDir(), libBaseName+".so")
		wholeLibs := sharedMod.GetStringList("whole_static_libs")
		staticLibs := sharedMod.GetStringList("static_libs")
		if len(sharedObjs) > 0 || len(wholeLibs) > 0 || len(staticLibs) > 0 {
			ldflags, libs := g.resolveLinkerArgs(sharedMod)
			vars := map[string]string{}
			if len(ldflags) > 0 {
				vars["ldflags"] = shellJoin(ldflags)
			}
			if len(libs) > 0 {
				vars["libs"] = shellJoin(libs)
			}
			vars["soname"] = libBaseName + ".so"

			implicits := g.collectLinkImplicits(sharedMod)

			inputs := sharedObjs

			if err := g.nw.Build(ninja.BuildEdge{
				Outputs:   []string{sharedTarget},
				Rule:      "link_shared",
				Inputs:    inputs,
				Implicits: implicits,
				Variables: vars,
			}); err != nil {
				return nil, err
			}
			targets = append(targets, sharedTarget)

			if libBaseName != mod.Name {
				aliasTarget := filepath.Join(g.libDir(), mod.Name+".so")
				if err := g.nw.Build(ninja.BuildEdge{
					Outputs: []string{aliasTarget},
					Rule:    "copy",
					Inputs:  []string{sharedTarget},
				}); err != nil {
					return nil, err
				}
				targets = append(targets, aliasTarget)
			}
		} else if g.opts.AllowMissingDeps {
			g.emitPhonyIfNeeded(sharedTarget)
			targets = append(targets, sharedTarget)
			if libBaseName != mod.Name {
				aliasTarget := filepath.Join(g.libDir(), mod.Name+".so")
				g.emitPhonyIfNeeded(aliasTarget)
				targets = append(targets, aliasTarget)
			}
		}
	}

	if buildStatic {
		staticTarget := filepath.Join(g.libDir(), libBaseName+".a")
		wholeLibs := staticMod.GetStringList("whole_static_libs")

		if len(wholeLibs) > 0 {
			// Composite or mixed archive: merge whole_static_libs (and staticObjs if present) via MRI script
			var archiveInputs []string
			for _, wl := range wholeLibs {
				archivePath := g.resolveStaticLibPath(wl)
				// A module imported through -bp may be a cc_prebuilt_library_static
				// whose srcs live in the dependency payload; the graph then names an
				// out/lib64 path that no rule ever writes. Use the payload archive.
				if _, statErr := os.Stat(archivePath); statErr != nil {
					alt := g.prebuiltArchive(wl)
					if alt != "" {
						archivePath = alt
					} else if g.moduleHasNoOutputs(wl) {
						// A module that exists but declares no sources (android17's
						// libbionic_panic_abort is one) has no archive edge at all.
						// Its correct representation is an empty archive.
						if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err == nil {
							_ = os.WriteFile(archivePath, []byte("!<arch>\n"), 0o644)
							fmt.Fprintf(os.Stderr, "[bp2ninja] whole_static_libs %s: emitted an empty archive\n", wl)
						}
					} else {
						fmt.Fprintf(os.Stderr, "[bp2ninja] whole_static_libs %s: graph output missing, prebuilt=%q dirs=%q\n",
							wl, alt, g.opts.PrebuiltLibDir)
					}
				}
				if g.opts.AllowMissingDeps {
					g.emitPhonyIfNeeded(archivePath)
				}
				archiveInputs = append(archiveInputs, archivePath)
			}
			mriScript := g.buildMRICommand(staticTarget, staticObjs, archiveInputs)
			implicits := g.collectLinkImplicits(staticMod)
			allInputs := append(staticObjs, archiveInputs...)

			if err := g.nw.Build(ninja.BuildEdge{
				Outputs:   []string{staticTarget},
				Rule:      "ar_mri",
				Inputs:    allInputs,
				Implicits: dedup(implicits),
				Variables: map[string]string{
					"cmd": mriScript,
				},
			}); err != nil {
				return nil, err
			}
			targets = append(targets, staticTarget)

			if libBaseName != mod.Name {
				aliasTarget := filepath.Join(g.libDir(), mod.Name+".a")
				if err := g.nw.Build(ninja.BuildEdge{
					Outputs: []string{aliasTarget},
					Rule:    "copy",
					Inputs:  []string{staticTarget},
				}); err != nil {
					return nil, err
				}
				targets = append(targets, aliasTarget)
			}
		} else if len(staticObjs) > 0 {
			implicits := g.collectLinkImplicits(staticMod)

			if err := g.nw.Build(ninja.BuildEdge{
				Outputs:   []string{staticTarget},
				Rule:      "archive_static",
				Inputs:    staticObjs,
				Implicits: implicits,
			}); err != nil {
				return nil, err
			}
			targets = append(targets, staticTarget)

			if libBaseName != mod.Name {
				aliasTarget := filepath.Join(g.libDir(), mod.Name+".a")
				if err := g.nw.Build(ninja.BuildEdge{
					Outputs: []string{aliasTarget},
					Rule:    "copy",
					Inputs:  []string{staticTarget},
				}); err != nil {
					return nil, err
				}
				targets = append(targets, aliasTarget)
			}
		} else if g.opts.AllowMissingDeps {
			g.emitPhonyIfNeeded(staticTarget)
			targets = append(targets, staticTarget)
			if libBaseName != mod.Name {
				aliasTarget := filepath.Join(g.libDir(), mod.Name+".a")
				g.emitPhonyIfNeeded(aliasTarget)
				targets = append(targets, aliasTarget)
			}
		}
	}

	return targets, nil
}

func (g *Generator) generateCcTest(mod *eval.EvaluatedModule) ([]string, error) {
	objs, err := g.compileCcSources(mod)
	if err != nil || len(objs) == 0 {
		return nil, err
	}

	target := filepath.Join(g.opts.OutDir, "tests", mod.Name)
	ldflags, libs := g.resolveLinkerArgs(mod)
	libs = append(libs, "-lgtest", "-lgtest_main")

	vars := map[string]string{}
	if len(ldflags) > 0 {
		vars["ldflags"] = shellJoin(ldflags)
	}
	vars["libs"] = shellJoin(libs)

	implicits := g.collectLinkImplicits(mod)

	err = g.nw.Build(ninja.BuildEdge{
		Outputs:   []string{target},
		Rule:      "link_binary",
		Inputs:    objs,
		Implicits: implicits,
		Variables: vars,
	})
	return []string{target}, err
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (g *Generator) compileCcSources(mod *eval.EvaluatedModule) ([]string, error) {
	return g.compileCcSourcesWithSuffix(mod, "")
}

func (g *Generator) compileCcSourcesWithSuffix(mod *eval.EvaluatedModule, suffix string) ([]string, error) {
	srcs := g.ResolveSrcs(mod)
	if len(srcs) == 0 {
		return nil, nil
	}

	cxxIncludes := dedup(g.resolveIncludeDirs(mod, true))
	ccIncludes := dedup(g.resolveIncludeDirs(mod, false))
	archFlags := g.archCodegenFlags()
	if !g.isHostModule(mod) {
		archFlags = append(archFlags, g.crossTargetFlags()...)
	}
	bpCflags := stripIncludeFlags(mod.GetStringList("cflags"))
	bpCppflags := stripIncludeFlags(mod.GetStringList("cppflags"))
	conlyflags := dedup(mod.GetStringList("conlyflags"))

	// User explicit flags (prioritized over generated flags)
	userCflags := stripIncludeFlags(g.opts.CliCflags)
	userCppflags := stripIncludeFlags(g.opts.CliCppflags)
	userAsflags := g.opts.CliAsflags
	if len(userCflags) == 0 && len(userCppflags) == 0 && len(g.opts.EnvCflags) == 0 && len(g.opts.EnvCppflags) == 0 {
		userCflags = stripIncludeFlags(g.opts.ExtraCflags)
		userCppflags = stripIncludeFlags(g.opts.ExtraCppflags)
		userAsflags = g.opts.ExtraAsflags
	}
	envCflags := stripIncludeFlags(g.opts.EnvCflags)
	envCppflags := stripIncludeFlags(g.opts.EnvCppflags)
	envAsflags := g.opts.EnvAsflags

	var stdCppflags []string
	if g.isHostModule(mod) && g.opts.ClangCxxPath != "" {
		clangHostLib := filepath.Join(filepath.Dir(filepath.Dir(g.opts.ClangCxxPath)), "lib", "x86_64-unknown-linux-gnu")
		if fi, err := os.Stat(clangHostLib); err == nil && fi.IsDir() {
			// -stdlib only matters when linking; clang warns that it is unused
			// during compilation and -Werror makes that fatal, so the pair is
			// emitted together rather than dropping the flag a link may need.
			stdCppflags = append(stdCppflags, "-stdlib=libc++", "-Wno-unused-command-line-argument")
		}
	}
	if !g.isHostModule(mod) {
		hasRttiFlag := hasAnyFlag([]string{"-fno-rtti", "-frtti"}, bpCppflags, userCppflags, envCppflags, bpCflags, userCflags, envCflags)
		if !hasRttiFlag {
			if mod.GetBool("rtti") {
				stdCppflags = append(stdCppflags, "-frtti")
			} else {
				stdCppflags = append(stdCppflags, "-fno-rtti")
			}
		}
		if g.opts.NDKDir == "" && mod.GetString("stl") != "none" && len(g.platformCxxIncludeDirs()) > 0 {
			if !hasAnyFlag([]string{"-nostdinc", "-nostdinc++"}, bpCppflags, userCppflags, envCppflags, bpCflags, userCflags, envCflags) {
				stdCppflags = append(stdCppflags, "-nostdinc++")
			}
		}
	}

	// Apply C / C++ standard properties (c_std, cpp_std)
	if cStd := mod.GetString("c_std"); cStd != "" {
		conlyflags = append(conlyflags, "-std="+cStd)
	}
	if cppStd := mod.GetString("cpp_std"); cppStd != "" {
		if cppStd == "experimental" {
			stdCppflags = append(stdCppflags, "-std=gnu++20")
		} else {
			stdCppflags = append(stdCppflags, "-std="+cppStd)
		}
	}

	// Base flags: blueprint flags + archFlags + standard flags + ambient env flags
	baseCflags := append([]string{}, bpCflags...)
	baseCflags = append(baseCflags, archFlags...)
	baseCflags = append(baseCflags, "-fPIC")
	baseCflags = append(baseCflags, envCflags...)

	baseCppflags := append([]string{}, bpCppflags...)
	baseCppflags = append(baseCppflags, archFlags...)
	baseCppflags = append(baseCppflags, stdCppflags...)
	baseCppflags = append(baseCppflags, envCppflags...)

	asflags := mod.GetStringList("asflags")
	hasAssemblyDef := false
	for _, f := range asflags {
		if strings.HasPrefix(f, "-D__ASSEMBLY__") {
			hasAssemblyDef = true
			break
		}
	}
	for _, f := range append(userAsflags, envAsflags...) {
		if strings.HasPrefix(f, "-D__ASSEMBLY__") {
			hasAssemblyDef = true
			break
		}
	}
	if !hasAssemblyDef {
		asflags = append(asflags, "-D__ASSEMBLY__")
	}
	asflags = append(asflags, archFlags...)
	asflags = append(asflags, fmt.Sprintf("-DPLATFORM_SDK_VERSION=%d", g.opts.APILevel))
	asflags = append(asflags, "-fPIC")
	asflags = append(asflags, envAsflags...)

	if g.opts.IncludeRoot != "" {
		baseCflags = g.fixupIncludePaths(baseCflags)
		baseCppflags = g.fixupIncludePaths(baseCppflags)
		asflags = g.fixupIncludePaths(asflags)
	}

	baseCflags = dedup(baseCflags)
	baseCppflags = dedup(baseCppflags)
	conlyflags = dedup(conlyflags)

	// Order-only dependencies for generated headers
	var orderOnlyDeps []string
	genHeaders := append(mod.GetStringList("generated_headers"), mod.GetStringList("export_generated_headers")...)
	for _, gh := range genHeaders {
		if outs, ok := g.moduleOutputs[gh]; ok {
			orderOnlyDeps = append(orderOnlyDeps, outs...)
		} else if ghMod, ok := g.moduleMap[gh]; ok && ghMod.Type == "genrule" {
			for _, out := range ghMod.GetStringList("out") {
				orderOnlyDeps = append(orderOnlyDeps, filepath.Join(g.opts.OutDir, "gen", gh, out))
			}
		}
	}
	for _, lib := range append(mod.GetAllStringList("shared_libs"), mod.GetAllStringList("static_libs")...) {
		if libMod, ok := g.moduleMap[lib]; ok {
			for _, gh := range libMod.GetStringList("export_generated_headers") {
				if outs, ok := g.moduleOutputs[gh]; ok {
					orderOnlyDeps = append(orderOnlyDeps, outs...)
				}
			}
		}
	}

	// 1. Process all .proto sources and emit protoc rules
	protoGenDir := filepath.Join(g.opts.OutDir, "gen", mod.Name)
	var modProtoHeaders []string
	var effectiveSrcs []string

	for _, src := range srcs {
		ext := filepath.Ext(src)
		if ext == ".proto" {
			pbRel := strings.TrimSuffix(src, ext)
			pbSrc := filepath.Join(protoGenDir, pbRel+".pb.cc")
			pbHdr := filepath.Join(protoGenDir, pbRel+".pb.h")
			modProtoHeaders = append(modProtoHeaders, pbHdr)
			g.protoHeaders[mod.Name] = append(g.protoHeaders[mod.Name], pbHdr)

			pbArgs := []string{cppProtoOutArg(mod, protoGenDir), "-I."}
			if mod.Dir != "" && mod.Dir != "." {
				pbArgs = append(pbArgs, "-I"+mod.Dir)
			}
			if pDir := filepath.Dir(src); pDir != "." {
				pbArgs = append(pbArgs, "-I"+pDir)
			}
			if protoProps := mod.GetMap("proto"); protoProps != nil {
				if linc, ok := protoProps["local_include_dirs"].([]interface{}); ok {
					for _, d := range linc {
						if s, ok := d.(string); ok {
							pDir := s
							if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(s) {
								pDir = filepath.Clean(filepath.Join(mod.Dir, s))
							}
							pbArgs = append(pbArgs, "-I"+pDir)
						}
					}
				}
				if rinc, ok := protoProps["include_dirs"].([]interface{}); ok {
					for _, d := range rinc {
						if s, ok := d.(string); ok {
							pbArgs = append(pbArgs, "-I"+s)
							if g.opts.TopDir != "" && g.opts.TopDir != "." && !filepath.IsAbs(s) {
								pbArgs = append(pbArgs, "-I"+filepath.Join(g.opts.TopDir, s))
							}
						}
					}
				}
			}
			for _, inc := range cxxIncludes {
				if len(inc) > 2 && inc[:2] == "-I" {
					pbArgs = append(pbArgs, inc)
				} else {
					pbArgs = append(pbArgs, "-I"+inc)
				}
			}
			pbArgs = append(pbArgs, src)

			if err := g.nw.Build(ninja.BuildEdge{
				Outputs: []string{pbSrc, pbHdr},
				Rule:    "protoc",
				Inputs:  []string{src},
				Variables: map[string]string{
					"protoc_args": shellJoin(pbArgs),
				},
			}); err != nil {
				return nil, fmt.Errorf("proto edge: %w", err)
			}
			effectiveSrcs = append(effectiveSrcs, pbSrc)
		} else if ext == ".sysprop" {
			// .sysprop sources in cc modules generate C++ via the sysprop
			// tool (upstream cc sysprop source provider produces <name>.sysprop.cpp/h).
			base := filepath.Base(src)
			spCpp := filepath.Join(protoGenDir, base+".cpp")
			spHdr := filepath.Join(protoGenDir, base+".h")
			if err := g.nw.Build(ninja.BuildEdge{
				Outputs: []string{spCpp, spHdr},
				Rule:    "sysprop_cpp",
				Inputs:  []string{src},
			}); err != nil {
				return nil, fmt.Errorf("sysprop edge: %w", err)
			}
			modProtoHeaders = append(modProtoHeaders, spHdr)
			effectiveSrcs = append(effectiveSrcs, spCpp)
		} else {
			effectiveSrcs = append(effectiveSrcs, src)
		}
	}

	if len(modProtoHeaders) > 0 {
		protoIncs := []string{"-I" + protoGenDir}
		for _, hdr := range modProtoHeaders {
			if dir := filepath.Dir(hdr); dir != protoGenDir {
				protoIncs = append(protoIncs, "-I"+dir)
			}
		}
		cxxIncludes = dedup(append(cxxIncludes, protoIncs...))
		ccIncludes = dedup(append(ccIncludes, protoIncs...))
		orderOnlyDeps = append(orderOnlyDeps, modProtoHeaders...)
	}

	// 2. Process AIDL sources from aidl.libs or .aidl in srcs
	var aidlSrcs []string
	var aidlHdrs []string
	var aidlIncludeDirs []string
	var aidlFlags []string

	aidlProps := mod.GetMap("aidl")
	if aidlProps != nil {
		visited := make(map[string]bool)
		if libs, ok := aidlProps["libs"].([]interface{}); ok {
			for _, l := range libs {
				if libName, ok := l.(string); ok && libName != "" {
					subSrcs, subHdrs, subIncs := g.collectAidlLibraryClosure(libName, visited)
					aidlSrcs = append(aidlSrcs, subSrcs...)
					aidlHdrs = append(aidlHdrs, subHdrs...)
					aidlIncludeDirs = append(aidlIncludeDirs, subIncs...)
				}
			}
		}
		if incDirs, ok := aidlProps["include_dirs"].([]interface{}); ok {
			for _, d := range incDirs {
				if s, ok := d.(string); ok && s != "" {
					if g.opts.TopDir != "" && g.opts.TopDir != "." && !filepath.IsAbs(s) {
						aidlIncludeDirs = append(aidlIncludeDirs, filepath.Clean(filepath.Join(g.opts.TopDir, s)))
					} else {
						aidlIncludeDirs = append(aidlIncludeDirs, s)
					}
				}
			}
		}
		if localIncDirs, ok := aidlProps["local_include_dirs"].([]interface{}); ok {
			for _, d := range localIncDirs {
				if s, ok := d.(string); ok && s != "" {
					if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(s) {
						aidlIncludeDirs = append(aidlIncludeDirs, filepath.Clean(filepath.Join(mod.Dir, s)))
					} else {
						aidlIncludeDirs = append(aidlIncludeDirs, s)
					}
				}
			}
		}
		if flags, ok := aidlProps["flags"].([]interface{}); ok {
			for _, f := range flags {
				if s, ok := f.(string); ok && s != "" {
					aidlFlags = append(aidlFlags, s)
				}
			}
		}
	}

	// Filter out .aidl files from effectiveSrcs and collect them into aidlSrcs
	var nonAidlEffectiveSrcs []string
	for _, s := range effectiveSrcs {
		if strings.HasSuffix(s, ".aidl") {
			aidlSrcs = append(aidlSrcs, s)
		} else {
			nonAidlEffectiveSrcs = append(nonAidlEffectiveSrcs, s)
		}
	}
	effectiveSrcs = nonAidlEffectiveSrcs
	if len(aidlSrcs) > 0 {
		if mod.Dir != "" && mod.Dir != "." {
			aidlIncludeDirs = append(aidlIncludeDirs, mod.Dir)
		} else {
			aidlIncludeDirs = append(aidlIncludeDirs, ".")
		}
	}
	aidlSrcs = dedup(aidlSrcs)
	aidlHdrs = dedup(aidlHdrs)
	aidlIncludeDirs = dedup(aidlIncludeDirs)

	var modAidlHeaders []string
	if len(aidlSrcs) > 0 {
		aidlGenDir := filepath.Join(g.opts.OutDir, "gen", mod.Name, "aidl")
		var aidlImports []string
		for _, inc := range aidlIncludeDirs {
			aidlImports = append(aidlImports, "-I"+inc)
		}

		for _, src := range aidlSrcs {
			relPath := ""
			for _, inc := range aidlIncludeDirs {
				prefix := inc + "/"
				if strings.HasPrefix(src, prefix) {
					relPath = strings.TrimPrefix(src, prefix)
					break
				}
			}
			if relPath == "" {
				if mod.Dir != "" && mod.Dir != "." && strings.HasPrefix(src, mod.Dir+"/") {
					relPath = strings.TrimPrefix(src, mod.Dir+"/")
				} else {
					relPath = filepath.Base(src)
				}
			}

			relDir := filepath.Dir(relPath)
			baseName := strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath))
			shortName := baseName
			if len(baseName) >= 2 && baseName[0] == 'I' && strings.ToUpper(baseName[:2])[1] == baseName[1] {
				shortName = strings.TrimPrefix(baseName, "I")
			}

			cppFile := filepath.Join(aidlGenDir, relDir, baseName+".cpp")
			headerI := filepath.Join(aidlGenDir, relDir, baseName+".h")
			headerBn := filepath.Join(aidlGenDir, relDir, "Bn"+shortName+".h")
			headerBp := filepath.Join(aidlGenDir, relDir, "Bp"+shortName+".h")

			vars := map[string]string{
				"header_dir": aidlGenDir,
				"out_dir":    aidlGenDir,
				"imports":    shellJoin(aidlImports),
			}
			if len(aidlFlags) > 0 {
				vars["optional_flags"] = shellJoin(aidlFlags)
			}

			if err := g.nw.Build(ninja.BuildEdge{
				Outputs:         []string{cppFile},
				ImplicitOutputs: []string{headerI, headerBn, headerBp},
				Rule:            "aidl_cpp",
				Inputs:          []string{src},
				Implicits:       aidlHdrs,
				Variables:       vars,
			}); err != nil {
				return nil, fmt.Errorf("aidl_cpp edge: %w", err)
			}

			effectiveSrcs = append(effectiveSrcs, cppFile)
			modAidlHeaders = append(modAidlHeaders, headerI, headerBn, headerBp)
			g.aidlHeaders[mod.Name] = append(g.aidlHeaders[mod.Name], headerI, headerBn, headerBp)
		}

		cxxIncludes = dedup(append(cxxIncludes, "-I"+aidlGenDir))
		ccIncludes = dedup(append(ccIncludes, "-I"+aidlGenDir))
		baseCflags = append(baseCflags, "-DLIBBINDER_EXPORTED=__attribute__((visibility(\"default\")))")
		baseCflags = dedup(baseCflags)
		orderOnlyDeps = append(orderOnlyDeps, modAidlHeaders...)
	}

	// Pull order-only dependencies from referenced libraries' generated proto headers
	depLibs := append(mod.GetAllStringList("shared_libs"), mod.GetAllStringList("static_libs")...)
	depLibs = append(depLibs, mod.GetAllStringList("whole_static_libs")...)
	depLibs = append(depLibs, mod.GetAllStringList("header_libs")...)
	for _, lib := range depLibs {
		if hdrs, ok := g.protoHeaders[lib]; ok {
			orderOnlyDeps = append(orderOnlyDeps, hdrs...)
		}
		if hdrs, ok := g.aconfigHeaders[lib]; ok {
			orderOnlyDeps = append(orderOnlyDeps, hdrs...)
		}
		if hdrs, ok := g.aidlHeaders[lib]; ok {
			orderOnlyDeps = append(orderOnlyDeps, hdrs...)
		}
	}
	orderOnlyDeps = dedup(orderOnlyDeps)

	objDir := g.objDir(mod.Name + suffix)
	var objs []string

	filterUserFlags := func(base []string, user []string) []string {
		if len(user) == 0 {
			return base
		}
		userSet := make(map[string]bool, len(user))
		for _, u := range user {
			userSet[u] = true
		}
		var res []string
		for _, b := range base {
			if !userSet[b] {
				res = append(res, b)
			}
		}
		return res
	}

	for _, src := range effectiveSrcs {
		ext := filepath.Ext(src)
		rule := "cc_compile"
		var flags []string

		switch ext {
		case ".cpp", ".cc", ".cxx":
			rule = "cxx_compile"
			allUser := append(append([]string{}, userCflags...), userCppflags...)
			flags = append(flags, filterUserFlags(baseCflags, allUser)...)
			flags = append(flags, filterUserFlags(baseCppflags, allUser)...)
			// Explicit user -cflags and -cxxflags always take final priority
			flags = append(flags, userCflags...)
			flags = append(flags, userCppflags...)
		case ".c":
			rule = "cc_compile"
			flags = append(flags, filterUserFlags(baseCflags, userCflags)...)
			flags = append(flags, filterUserFlags(conlyflags, userCflags)...)
			// Explicit user -cflags always take final priority
			flags = append(flags, userCflags...)
		case ".s", ".S":
			rule = "as_compile"
			flags = append(flags, filterUserFlags(asflags, userAsflags)...)
			// Explicit user -asflags always take final priority
			flags = append(flags, userAsflags...)
		case ".asm":
			rule = "asm_nasm"
		default:
			// Not a C/C++ source (e.g. aidl, etc.)
			continue
		}
		flags = dedup(flags)

		isPreprocess := false
		for _, f := range flags {
			if f == "-E" {
				isPreprocess = true
				break
			}
		}
		if isPreprocess {
			if rule == "cxx_compile" {
				rule = "cxx_preprocess"
			} else if rule == "cc_compile" {
				rule = "cc_preprocess"
			}
			var nonCFlags []string
			for _, f := range flags {
				if f != "-c" {
					nonCFlags = append(nonCFlags, f)
				}
			}
			flags = nonCFlags
		}

		baseName := strings.TrimSuffix(src, ext)
		// Generated sources (out/gen/<mod>/...) keep their layout relative
		// to the module's gen dir instead of nesting out/obj/<mod>/out/gen/...
		if rel, ok := strings.CutPrefix(baseName, filepath.Join(g.opts.OutDir, "gen")+"/"); ok {
			if i := strings.Index(rel, "/"); i >= 0 {
				baseName = rel[i+1:]
			}
		}
		objFile := filepath.Join(objDir, baseName+".o")
		objs = append(objs, objFile)

		srcIncludes := ccIncludes
		if ext == ".cpp" || ext == ".cc" || ext == ".cxx" {
			srcIncludes = cxxIncludes
		}

		vars := map[string]string{}
		if rule == "as_compile" {
			if len(flags) > 0 {
				vars["asflags"] = shellJoin(flags)
			}
		} else if rule == "asm_nasm" {
			af := append([]string{}, mod.GetStringList("asflags")...)
			af = append(af, "-I"+filepath.Dir(src))
			for _, inc := range ccIncludes {
				if len(inc) > 2 && inc[:2] == "-I" {
					af = append(af, inc)
				} else {
					af = append(af, "-I"+inc)
				}
			}
			if len(af) > 0 {
				vars["asflags"] = shellJoin(af)
			}
		} else {
			if len(flags) > 0 {
				vars["cflags"] = shellJoin(flags)
			}
		}
		if len(srcIncludes) > 0 {
			vars["includes"] = shellJoin(srcIncludes)
		}

		if err := g.nw.Build(ninja.BuildEdge{
			Outputs:   []string{objFile},
			Rule:      rule,
			Inputs:    []string{src},
			OrderOnly: orderOnlyDeps,
			Variables: vars,
		}); err != nil {
			return nil, err
		}
	}

	return objs, nil
}

func (g *Generator) resolveIncludeDir(dir string) string {
	if filepath.IsAbs(dir) {
		return dir
	}
	// 1. Direct relative to BpDir
	if g.opts.BpDir != "" {
		candBp := filepath.Join(g.opts.BpDir, dir)
		if fi, err := os.Stat(candBp); err == nil && fi.IsDir() {
			return candBp
		}
	}
	// 2. Direct relative to TopDir
	if g.opts.TopDir != "" && g.opts.TopDir != "." {
		candTop := filepath.Join(g.opts.TopDir, dir)
		if fi, err := os.Stat(candTop); err == nil && fi.IsDir() {
			return candTop
		}
		// Check if TopDir matches first segment of dir (e.g. dir="bionic/libc", TopDir=".../bionic")
		topBase := filepath.Base(g.opts.TopDir)
		if idx := strings.Index(dir, "/"); idx != -1 && (dir[:idx] == topBase || strings.HasSuffix(g.opts.TopDir, "/"+dir[:idx])) {
			candStrip := filepath.Join(g.opts.TopDir, dir[idx+1:])
			if fi, err := os.Stat(candStrip); err == nil && fi.IsDir() {
				return candStrip
			}
		}
	}
	// 3. Relative to IncludeRoot
	if g.opts.IncludeRoot != "" {
		candInc := filepath.Join(g.opts.IncludeRoot, dir)
		if fi, err := os.Stat(candInc); err == nil && fi.IsDir() {
			return candInc
		}
	}
	// Fallback
	if g.opts.TopDir != "" && g.opts.TopDir != "." {
		return filepath.Join(g.opts.TopDir, dir)
	}
	if g.opts.IncludeRoot != "" {
		return filepath.Join(g.opts.IncludeRoot, dir)
	}
	return dir
}

func (g *Generator) resolveIncludeDirs(mod *eval.EvaluatedModule, isCpp ...bool) []string {
	cxxMode := false
	if len(isCpp) > 0 && isCpp[0] {
		cxxMode = true
	}
	var incs []string

	// Always include the module root directory itself (Soong default for #include <local_header.h>)
	modDir := "."
	if mod.Dir != "" && mod.Dir != "." {
		modDir = mod.Dir
	}
	incs = append(incs, "-I"+modDir)
	for _, dir := range mod.GetAllStringList("local_include_dirs") {
		incPath := dir
		if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(dir) {
			incPath = filepath.Clean(filepath.Join(mod.Dir, dir))
		}
		incs = append(incs, "-I"+incPath)
	}
	for _, dir := range mod.GetAllStringList("export_include_dirs") {
		incPath := dir
		if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(dir) {
			incPath = filepath.Clean(filepath.Join(mod.Dir, dir))
		}
		incs = append(incs, "-I"+incPath)
	}
	for _, dir := range mod.GetAllStringList("include_dirs") {
		incs = append(incs, "-I"+g.resolveIncludeDir(dir))
	}

	// Dependents of sysprop_library compile against its generated headers.
	syspropRefs := append(mod.GetAllStringList("shared_libs"), mod.GetAllStringList("static_libs")...)
	syspropRefs = append(syspropRefs, mod.GetAllStringList("header_libs")...)
	for _, lib := range syspropRefs {
		if libMod, ok := g.moduleMap[lib]; ok && libMod.Type == "sysprop_library" {
			incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", libMod.Name))
		}
	}

	// Pull include dirs from referenced header_libs in moduleMap (including transitive export_header_lib_headers)
	visitedHl := make(map[string]bool)
	var queueHl []string
	queueHl = append(queueHl, mod.GetAllStringList("header_libs")...)
	for len(queueHl) > 0 {
		hl := queueHl[0]
		queueHl = queueHl[1:]
		if visitedHl[hl] {
			continue
		}
		visitedHl[hl] = true
		if hlMod, ok := g.moduleMap[hl]; ok {
			if hlMod.Type == "cc_aconfig_library" {
				incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", hlMod.Name, "include"))
			}
			if hlMod.Type == "sysprop_library" {
				// Dependents compile against the sysprop-generated headers.
				incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", hlMod.Name))
			}
			for _, dir := range hlMod.GetStringList("export_include_dirs") {
				incPath := dir
				if hlMod.Dir != "" && hlMod.Dir != "." && !filepath.IsAbs(dir) {
					incPath = filepath.Clean(filepath.Join(hlMod.Dir, dir))
				}
				incs = append(incs, "-I"+incPath)
			}
			for _, dir := range hlMod.GetStringList("local_include_dirs") {
				incPath := dir
				if hlMod.Dir != "" && hlMod.Dir != "." && !filepath.IsAbs(dir) {
					incPath = filepath.Clean(filepath.Join(hlMod.Dir, dir))
				}
				incs = append(incs, "-I"+incPath)
			}
			hasProto := len(g.protoHeaders[hl]) > 0
			if !hasProto {
				for _, s := range hlMod.GetStringList("srcs") {
					if strings.HasSuffix(s, ".proto") {
						hasProto = true
						break
					}
				}
			}
			if hasProto {
				incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", hl))
			}
			if aidlProps := hlMod.GetMap("aidl"); aidlProps != nil {
				if exp, ok := aidlProps["export_aidl_headers"].(bool); ok && exp {
					incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", hlMod.Name, "aidl"))
				}
			}
			queueHl = append(queueHl, hlMod.GetStringList("export_header_lib_headers")...)
		} else if len(g.protoHeaders[hl]) > 0 {
			incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", hl))
		}
	}

	// Pull include dirs from referenced shared_libs and static_libs in moduleMap
	allLibs := append(mod.GetAllStringList("shared_libs"), mod.GetAllStringList("static_libs")...)
	allLibs = append(allLibs, mod.GetAllStringList("whole_static_libs")...)
	for _, lib := range allLibs {
		if strings.HasSuffix(lib, "-cpp") {
			base := strings.TrimSuffix(lib, "-cpp")
			if idx := strings.Index(base, "-V"); idx != -1 {
				base = base[:idx]
			}
			incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", base, "cpp", "include"))
		} else if strings.HasSuffix(lib, "-ndk") {
			base := strings.TrimSuffix(lib, "-ndk")
			if idx := strings.Index(base, "-V"); idx != -1 {
				base = base[:idx]
			}
			incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", base, "ndk", "include"))
		}
		if libMod, ok := g.moduleMap[lib]; ok {
			if libMod.Type == "cc_aconfig_library" {
				incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", libMod.Name, "include"))
			}
			if libMod.Type == "aidl_interface" {
				incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", libMod.Name, "cpp", "include"))
				incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", libMod.Name, "ndk", "include"))
			}
			for _, dir := range libMod.GetStringList("export_include_dirs") {
				incPath := dir
				if libMod.Dir != "" && libMod.Dir != "." && !filepath.IsAbs(dir) {
					incPath = filepath.Clean(filepath.Join(libMod.Dir, dir))
				}
				incs = append(incs, "-I"+incPath)
			}
			for _, gh := range libMod.GetStringList("export_generated_headers") {
				if ghMod, ok := g.moduleMap[gh]; ok && ghMod.Type == "xsd_config" {
					incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", gh, "cpp", "include"))
				} else {
					incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", gh))
				}
			}
			hasProto := len(g.protoHeaders[lib]) > 0
			if !hasProto {
				for _, s := range libMod.GetStringList("srcs") {
					if strings.HasSuffix(s, ".proto") {
						hasProto = true
						break
					}
				}
			}
			if hasProto {
				incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", lib))
			}
			if aidlProps := libMod.GetMap("aidl"); aidlProps != nil {
				if exp, ok := aidlProps["export_aidl_headers"].(bool); ok && exp {
					incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", libMod.Name, "aidl"))
				}
			}
			for _, hl := range libMod.GetStringList("export_header_lib_headers") {
				if !visitedHl[hl] {
					queueHl = append(queueHl, hl)
				}
			}
		} else if len(g.protoHeaders[lib]) > 0 {
			incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", lib))
		}
	}

	// Process any transitive header_libs enqueued from shared/static libs
	for len(queueHl) > 0 {
		hl := queueHl[0]
		queueHl = queueHl[1:]
		if visitedHl[hl] {
			continue
		}
		visitedHl[hl] = true
		if hlMod, ok := g.moduleMap[hl]; ok {
			for _, dir := range hlMod.GetStringList("export_include_dirs") {
				incPath := dir
				if hlMod.Dir != "" && hlMod.Dir != "." && !filepath.IsAbs(dir) {
					incPath = filepath.Clean(filepath.Join(hlMod.Dir, dir))
				}
				incs = append(incs, "-I"+incPath)
			}
			hasProto := len(g.protoHeaders[hl]) > 0
			if !hasProto {
				for _, s := range hlMod.GetStringList("srcs") {
					if strings.HasSuffix(s, ".proto") {
						hasProto = true
						break
					}
				}
			}
			if hasProto {
				incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", hl))
			}
			if aidlProps := hlMod.GetMap("aidl"); aidlProps != nil {
				if exp, ok := aidlProps["export_aidl_headers"].(bool); ok && exp {
					incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", hlMod.Name, "aidl"))
				}
			}
			queueHl = append(queueHl, hlMod.GetStringList("export_header_lib_headers")...)
		} else if len(g.protoHeaders[hl]) > 0 {
			incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", hl))
		}
	}

	// Add module's own generated proto directory if it contains proto sources
	for _, s := range mod.GetStringList("srcs") {
		if strings.HasSuffix(s, ".proto") {
			incs = append(incs, "-I"+filepath.Join(g.opts.OutDir, "gen", mod.Name))
			break
		}
	}

	// Generated headers directories
	genHeaders := append(append(mod.GetAllStringList("generated_headers"), mod.GetAllStringList("export_generated_headers")...), mod.GetAllStringList("generated_sources")...)
	for _, gh := range genHeaders {
		genBase := filepath.Join(g.opts.OutDir, "gen", gh)
		if ghMod, ok := g.moduleMap[gh]; ok && ghMod.Type == "xsd_config" {
			incs = append(incs, "-I"+filepath.Join(genBase, "cpp", "include"))
			continue
		}
		incs = append(incs, "-I"+genBase)
		if ghMod, ok := g.moduleMap[gh]; ok {
			for _, expDir := range ghMod.GetStringList("export_include_dirs") {
				if expDir == "" {
					continue
				}
				incs = append(incs, "-I"+filepath.Clean(filepath.Join(genBase, expDir)))
			}
		}
	}

	// Fallback to local ./include if present
	localInc := "include"
	if mod.Dir != "" && mod.Dir != "." {
		localInc = filepath.Join(mod.Dir, "include")
	}
	if fi, err := os.Stat(filepath.Join(g.opts.BpDir, localInc)); err == nil && fi.IsDir() {
		incs = append(incs, "-I"+localInc)
	}

	// Partition includes into strict tiered precedence buckets:
	// Precedence order: Tier 2 (Module & user includes) > Tier 3 (Tree dependencies) > Tier 4 (VNDK snapshots) > Tier 1 (Sysroot & APEX fallback)
	var tier1 []string
	var tier2 []string
	var tier3 []string
	var tier4 []string
	var idirafterIncs []string

	if !g.isHostModule(mod) {
		if cxxMode && g.opts.NDKDir == "" && mod.GetString("stl") != "none" {
			for _, cxxInc := range g.platformCxxIncludeDirs() {
				tier1 = append(tier1, "-isystem", cxxInc)
			}
		}
		for _, inc := range g.extraPrebuiltIncludeRoots() {
			if cxxMode {
				idirafterIncs = append(idirafterIncs, "-idirafter", inc)
			} else {
				tier1 = append(tier1, "-I"+inc)
			}
		}
		if g.opts.SysrootDir != "" {
			sysInc := filepath.Join(g.opts.SysrootDir, "include")
			if !cxxMode {
				if fi, err := os.Stat(sysInc); (err == nil && fi.IsDir()) || g.opts.AllowMissingDeps {
					tier1 = append(tier1, "-I"+sysInc)
				}
			} else if g.opts.NDKDir == "" {
				if fi, err := os.Stat(sysInc); err == nil && fi.IsDir() {
					idirafterIncs = append(idirafterIncs, "-idirafter", sysInc)
				}
			}
		}
	}

	// Extract explicit user CLI includes into Tier 0 (highest precedence)
	cliCflags := g.opts.CliCflags
	cliCppflags := g.opts.CliCppflags
	if len(cliCflags) == 0 && len(cliCppflags) == 0 && len(g.opts.EnvCflags) == 0 && len(g.opts.EnvCppflags) == 0 {
		cliCflags = g.opts.ExtraCflags
		cliCppflags = g.opts.ExtraCppflags
	}

	extractIncs := func(flags []string) []string {
		var incs []string
		for i := 0; i < len(flags); i++ {
			f := flags[i]
			if f == "-I" || f == "-isystem" || f == "-iquote" {
				if i+1 < len(flags) && flags[i+1] != "" && !strings.HasPrefix(flags[i+1], "-") {
					incs = append(incs, f, flags[i+1])
					i++
					continue
				}
			}
			if strings.HasPrefix(f, "-I") || strings.HasPrefix(f, "-isystem") || strings.HasPrefix(f, "-iquote") {
				incs = append(incs, f)
			}
		}
		return incs
	}

	cliCppIncs := extractIncs(cliCppflags)
	cliCIncs := extractIncs(cliCflags)

	parseIdirafter := func(flags []string) {
		for i := 0; i < len(flags); i++ {
			f := flags[i]
			if f == "-idirafter" && i+1 < len(flags) && flags[i+1] != "" {
				idirafterIncs = append(idirafterIncs, "-idirafter", flags[i+1])
				i++
			} else if strings.HasPrefix(f, "-idirafter=") {
				idirafterIncs = append(idirafterIncs, "-idirafter", strings.TrimPrefix(f, "-idirafter="))
			} else if strings.HasPrefix(f, "-idirafter") && len(f) > len("-idirafter") {
				idirafterIncs = append(idirafterIncs, "-idirafter", strings.TrimPrefix(f, "-idirafter"))
			}
		}
	}
	parseIdirafter(cliCppflags)
	parseIdirafter(cliCflags)
	parseIdirafter(g.opts.EnvCppflags)
	parseIdirafter(g.opts.EnvCflags)

	// Tier 0: Explicit user includes always have top priority over any other generated includes.
	// For C++ compilation (cxx_compile), -cppflags includes precede -cflags includes.
	// For C compilation (cc_compile), -cflags includes precede -cppflags includes.
	var tier0 []string
	if cxxMode {
		tier0 = append(append([]string{}, cliCppIncs...), cliCIncs...)
	} else {
		tier0 = append(append([]string{}, cliCIncs...), cliCppIncs...)
	}

	// Classify ambient environment includes from EnvCflags and EnvCppflags
	for _, flag := range append(g.opts.EnvCflags, g.opts.EnvCppflags...) {
		if strings.HasPrefix(flag, "-I") || strings.HasPrefix(flag, "-isystem") {
			if g.isDepOrApexScopedPath(flag) {
				// Any /apex/ or DEPENDENCY_PATH path from ambient environment (e.g. CFLAGS/CXXFLAGS exported by makeapex)
				// is strictly fallback (Tier 1) so it never shadows local source headers.
				tier1 = append(tier1, flag)
			} else if isVndkSnapshotPath(flag) {
				if g.opts.Vndk {
					tier4 = append(tier4, flag)
				}
			} else {
				tier2 = append(tier2, flag)
			}
		}
	}

	// Classify module includes, generated headers, and include_dirs into tiers
	for _, inc := range incs {
		if g.isDepOrApexScopedPath(inc) {
			tier1 = append(tier1, inc)
		} else if isVndkSnapshotPath(inc) {
			if g.opts.Vndk {
				tier4 = append(tier4, inc)
			}
		} else {
			tier2 = append(tier2, inc)
		}
	}

	for _, flag := range append(mod.GetStringList("cflags"), mod.GetStringList("cppflags")...) {
		if strings.HasPrefix(flag, "-I") || strings.HasPrefix(flag, "-isystem") {
			if g.isDepOrApexScopedPath(flag) {
				tier1 = append(tier1, flag)
			} else if isVndkSnapshotPath(flag) {
				if g.opts.Vndk {
					tier4 = append(tier4, flag)
				}
			} else {
				tier2 = append(tier2, flag)
			}
		}
	}

	// Auto-detect include dirs for referenced external dependencies from TopDir (ANDROID_BUILD_TOP)
	topModules := g.GetTopDirModules()
	var neededDeps []string
	for _, hl := range mod.GetAllStringList("header_libs") {
		if _, ok := g.moduleMap[hl]; !ok {
			neededDeps = append(neededDeps, hl, strings.TrimSuffix(hl, "_headers"))
		}
	}
	for _, sl := range mod.GetAllStringList("shared_libs") {
		if _, ok := g.moduleMap[sl]; !ok {
			neededDeps = append(neededDeps, sl, strings.TrimPrefix(sl, "lib"))
		}
	}
	for _, stl := range append(mod.GetAllStringList("static_libs"), mod.GetAllStringList("whole_static_libs")...) {
		if _, ok := g.moduleMap[stl]; !ok {
			neededDeps = append(neededDeps, stl, strings.TrimPrefix(stl, "lib"))
		}
	}

	for _, dep := range neededDeps {
		if dir, ok := topModules[dep]; ok {
			// Never point at the tree's external/libcxx{,abi}: the NDK
			// driver already provides its own c++/v1 as internal-isystem,
			// and a stale tree copy shadows it via -I (searched first),
			// breaking every C++ TU with undeclared-identifier errors
			// inside libc++'s own headers under new clang.
			base := filepath.Base(dir)
			if base == "libcxx" || base == "libcxxabi" {
				continue
			}
			if g.opts.SysrootDir != "" && (base == "libc" || strings.Contains(dir, "bionic") || strings.Contains(base, "bionic")) {
				continue
			}
			for _, sub := range []string{"include", "header_only_include", "include_jni", "util/include"} {
				candidate := filepath.Join(dir, sub)
				if fi, err := os.Stat(candidate); err == nil && fi.IsDir() {
					tier3 = append(tier3, "-I"+candidate)
				}
			}
			// VNDK snapshot headers go to Tier 4 (if enabled)
			if g.opts.Vndk {
				vndkCandidate := filepath.Join(dir, "include_vndk")
				if fi, err := os.Stat(vndkCandidate); err == nil && fi.IsDir() {
					tier4 = append(tier4, "-I"+vndkCandidate)
				}
			}
			if entries, err := os.ReadDir(dir); err == nil {
				for _, e := range entries {
					if e.IsDir() {
						subCandidate := filepath.Join(dir, e.Name(), "include")
						if fi, err := os.Stat(subCandidate); err == nil && fi.IsDir() {
							if strings.Contains(e.Name(), "vndk") {
								if g.opts.Vndk {
									tier4 = append(tier4, "-I"+subCandidate)
								}
							} else {
								tier3 = append(tier3, "-I"+subCandidate)
							}
						}
					}
				}
			}
		}
	}

	// Auto-discover configured VNDK snapshot headers into Tier 4 if enabled
	if g.opts.Vndk {
		tier4 = append(tier4, g.discoverVndkIncludes()...)
	}

	// Filter Tier 4 VNDK snapshot includes if APEX or DEPENDENCY_PATH platform headers are present in tier1 or tier2
	hasApexHeaders := false
	for _, inc := range append(tier1, tier2...) {
		if g.isDepOrApexScopedPath(inc) {
			hasApexHeaders = true
			break
		}
	}
	var filteredTier4 []string
	for _, inc := range tier4 {
		if hasApexHeaders && (g.opts.DisableSkipAbis || g.opts.SkipAbiLevel == 0) {
			// drop VNDK sysroot includes, but not module paths that merely
			// contain "vndk" (e.g. libvndksupport's local_include_dirs)
			if strings.Contains(inc, "/vndk/") || strings.Contains(inc, "/vndk-") {
				continue
			}
		}
		filteredTier4 = append(filteredTier4, inc)
	}

	// Include precedence hierarchy: Tier 0 (CLI user includes) > Tier 2 (Module & user includes) > Tier 3 (Tree dependencies) > Tier 4 (VNDK snapshots) > Tier 1 (Sysroot & APEX fallback) > idirafter fallback
	combined := append(append(append(append(tier0, tier2...), tier3...), filteredTier4...), tier1...)
	combined = append(combined, idirafterIncs...)

	var filtered []string
	for i := 0; i < len(combined); i++ {
		e := combined[i]
		if compoundFlags[e] {
			if i+1 < len(combined) && combined[i+1] != "" && !strings.HasPrefix(combined[i+1], "-") {
				filtered = append(filtered, e, combined[i+1])
				i++
			}
			continue
		}
		if e == "-I" || e == "-isystem" || e == "-idirafter" || e == "-iquote" {
			continue
		}
		if g.opts.IncludeRoot != "" && strings.HasPrefix(e, "-I") && !strings.HasPrefix(e, "-I/") {
			relPath := strings.TrimSpace(strings.TrimPrefix(e, "-I"))
			if _, err := os.Stat(relPath); err == nil {
				filtered = append(filtered, e)
				continue
			}
			if g.opts.TopDir != "" {
				topCandidate := filepath.Join(g.opts.TopDir, relPath)
				if _, err := os.Stat(topCandidate); err == nil {
					filtered = append(filtered, "-I"+topCandidate)
					continue
				}
			}
			candidate := filepath.Join(g.opts.IncludeRoot, relPath)
			if _, err2 := os.Stat(candidate); err2 == nil || g.opts.AllowMissingDeps {
				e = "-I" + candidate
			}
		}
		filtered = append(filtered, e)
	}
	return dedup(filtered)
}

func (g *Generator) discoverVndkIncludes() []string {
	if !g.opts.Vndk || g.opts.VndkDir == "" {
		return nil
	}
	api := g.opts.APILevel
	if api <= 0 {
		api = 34
	}

	// 1. Resolve versioned directory: <path>/v<api level>
	vDir := filepath.Join(g.opts.VndkDir, fmt.Sprintf("v%d", api))
	if fi, err := os.Stat(vDir); err != nil || !fi.IsDir() {
		// Fallback if VndkDir is already the versioned directory
		if fi2, err2 := os.Stat(g.opts.VndkDir); err2 == nil && fi2.IsDir() && strings.HasPrefix(filepath.Base(g.opts.VndkDir), "v") {
			vDir = g.opts.VndkDir
		} else {
			return nil
		}
	}

	var incs []string
	arch := g.opts.TargetArch
	if arch == "" {
		arch = "arm64"
	}
	archCandidates := []string{arch}
	if arch == "x32" {
		archCandidates = append(archCandidates, "x86_64", "x86")
	}

	for _, a := range archCandidates {
		archDir := filepath.Join(vDir, a)
		archInc := filepath.Join(archDir, "include")
		if fi, err := os.Stat(archInc); err == nil && fi.IsDir() {
			incs = append(incs, "-I"+archInc)
			_ = filepath.Walk(archInc, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return nil
				}
				if info.IsDir() {
					name := info.Name()
					// Skip internal libcxx/libcxxabi headers that conflict with authentic platform/sysroot libc++
					if strings.Contains(path, "libcxx") || strings.Contains(path, "libcxxabi") {
						return filepath.SkipDir
					}
					if name == "include" || name == "include_jni" || name == "kernel" {
						incs = append(incs, "-I"+path)
					}
					rel, _ := filepath.Rel(archInc, path)
					if strings.Count(rel, string(filepath.Separator)) > 3 {
						return filepath.SkipDir
					}
				}
				return nil
			})
			break
		}
	}

	commonInc := filepath.Join(vDir, "common", "include")
	if fi, err := os.Stat(commonInc); err == nil && fi.IsDir() {
		incs = append(incs, "-I"+commonInc)
	}

	return dedup(incs)
}

func (g *Generator) discoverVndkLibDirs() []string {
	if !g.opts.Vndk || g.opts.VndkDir == "" {
		return nil
	}
	api := g.opts.APILevel
	if api <= 0 {
		api = 34
	}

	vDir := filepath.Join(g.opts.VndkDir, fmt.Sprintf("v%d", api))
	if fi, err := os.Stat(vDir); err != nil || !fi.IsDir() {
		if fi2, err2 := os.Stat(g.opts.VndkDir); err2 == nil && fi2.IsDir() && strings.HasPrefix(filepath.Base(g.opts.VndkDir), "v") {
			vDir = g.opts.VndkDir
		} else {
			return nil
		}
	}

	var libDirs []string
	arch := g.opts.TargetArch
	if arch == "" {
		arch = "arm64"
	}
	archDir := filepath.Join(vDir, arch)
	if entries, err := os.ReadDir(archDir); err == nil {
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), "arch-") {
				sharedDir := filepath.Join(archDir, e.Name(), "shared")
				if fi, err := os.Stat(sharedDir); err == nil && fi.IsDir() {
					libDirs = append(libDirs, "-L"+sharedDir)
					if subEntries, err := os.ReadDir(sharedDir); err == nil {
						for _, se := range subEntries {
							if se.IsDir() {
								subPath := filepath.Join(sharedDir, se.Name())
								libDirs = append(libDirs, "-L"+subPath)
							}
						}
					}
				}
			}
		}
	}
	return dedup(libDirs)
}

func (g *Generator) fixupIncludePaths(flags []string) []string {
	if g.opts.IncludeRoot == "" {
		return flags
	}
	root := g.opts.IncludeRoot
	var out []string
	for _, f := range flags {
		if strings.HasPrefix(f, "-I") && !strings.HasPrefix(f, "-I/") {
			relPath := strings.TrimSpace(strings.TrimPrefix(f, "-I"))
			if _, err := os.Stat(relPath); err == nil {
				out = append(out, f)
				continue
			}
			if g.opts.TopDir != "" {
				topCandidate := filepath.Join(g.opts.TopDir, relPath)
				if _, err := os.Stat(topCandidate); err == nil {
					out = append(out, "-I"+topCandidate)
					continue
				}
			}
			candidate := filepath.Join(root, relPath)
			if _, err2 := os.Stat(candidate); err2 == nil || g.opts.AllowMissingDeps {
				f = "-I" + candidate
			}
		} else if strings.HasPrefix(f, "-include ") || strings.HasPrefix(f, "-include\t") {
			hdr := strings.TrimSpace(strings.TrimPrefix(f, "-include"))
			if !filepath.IsAbs(hdr) {
				if !strings.Contains(hdr, "/") {
					out = append(out, f)
					continue
				}
				if _, err := os.Stat(hdr); err == nil {
					out = append(out, f)
					continue
				}
				if g.opts.TopDir != "" {
					topCandidate := filepath.Join(g.opts.TopDir, hdr)
					if _, err := os.Stat(topCandidate); err == nil {
						out = append(out, "-include "+topCandidate)
						continue
					}
				}
				candidate := filepath.Join(root, hdr)
				if _, err2 := os.Stat(candidate); err2 == nil || g.opts.AllowMissingDeps {
					f = "-include " + candidate
				}
			}
		}
		out = append(out, f)
	}
	return out
}

func stripIncludeFlags(flags []string) []string {
	var clean []string
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if f == "-I" || f == "-isystem" || f == "-iquote" || f == "-idirafter" {
			if i+1 < len(flags) && !strings.HasPrefix(flags[i+1], "-") {
				i++
			}
			continue
		}
		if strings.HasPrefix(f, "-I") || strings.HasPrefix(f, "-isystem") || strings.HasPrefix(f, "-iquote") || strings.HasPrefix(f, "-idirafter") {
			continue
		}
		clean = append(clean, f)
	}
	return clean
}

func hasSharedFlag(flags []string) bool {
	for _, f := range flags {
		if f == "-shared" || f == "-Wl,-shared" || f == "-Wl,--shared" {
			return true
		}
	}
	return false
}

var compoundFlags = map[string]bool{
	"-isystem":           true,
	"-idirafter":         true,
	"-iquote":            true,
	"-include":           true,
	"-iprefix":           true,
	"-iwithprefix":       true,
	"-iwithprefixbefore": true,
	"-imacros":           true,
	"-MF":                true,
	"-MQ":                true,
	"-MT":                true,
	"-Xclang":            true,
	"-Xlinker":           true,
	"-Wl,-rpath":         true,
	"-install_name":      true,
	"-z":                 true,
}

func parseTargetFlag(items []string, i int) (val string, consumed int, ok bool) {
	item := items[i]
	if item == "-target" || item == "--target" {
		if i+1 < len(items) && items[i+1] != "" && !strings.HasPrefix(items[i+1], "-") {
			return items[i+1], 2, true
		}
		return "", 1, false
	}
	if strings.HasPrefix(item, "--target=") {
		v := strings.TrimPrefix(item, "--target=")
		if v != "" {
			return v, 1, true
		}
		return "", 1, false
	}
	if strings.HasPrefix(item, "-target=") {
		v := strings.TrimPrefix(item, "-target=")
		if v != "" {
			return v, 1, true
		}
		return "", 1, false
	}
	return "", 0, false
}

func parseSysrootFlag(items []string, i int) (val string, consumed int, ok bool) {
	item := items[i]
	if item == "-sysroot" || item == "--sysroot" {
		if i+1 < len(items) && items[i+1] != "" && !strings.HasPrefix(items[i+1], "-") {
			return items[i+1], 2, true
		}
		return "", 1, false
	}
	if strings.HasPrefix(item, "--sysroot=") {
		v := strings.TrimPrefix(item, "--sysroot=")
		if v != "" {
			return v, 1, true
		}
		return "", 1, false
	}
	if strings.HasPrefix(item, "-sysroot=") {
		v := strings.TrimPrefix(item, "-sysroot=")
		if v != "" {
			return v, 1, true
		}
		return "", 1, false
	}
	return "", 0, false
}

func dedup(items []string) []string {
	var lastTarget string
	hasTarget := false
	var lastSysroot string
	hasSysroot := false

	for i := 0; i < len(items); {
		if val, consumed, ok := parseTargetFlag(items, i); ok {
			lastTarget = val
			hasTarget = true
			i += consumed
			continue
		}
		if val, consumed, ok := parseSysrootFlag(items, i); ok {
			lastSysroot = val
			hasSysroot = true
			i += consumed
			continue
		}
		if compoundFlags[items[i]] && i+1 < len(items) {
			i += 2
			continue
		}
		i++
	}

	seen := make(map[string]bool)
	var res []string
	targetEmitted := false
	sysrootEmitted := false

	for i := 0; i < len(items); {
		if _, consumed, ok := parseTargetFlag(items, i); ok {
			if hasTarget && !targetEmitted {
				targetFlag := "--target=" + lastTarget
				res = append(res, targetFlag)
				seen[targetFlag] = true
				targetEmitted = true
			}
			i += consumed
			continue
		}
		if _, consumed, ok := parseSysrootFlag(items, i); ok {
			if hasSysroot && !sysrootEmitted {
				sysrootFlag := "--sysroot=" + lastSysroot
				res = append(res, sysrootFlag)
				seen[sysrootFlag] = true
				sysrootEmitted = true
			}
			i += consumed
			continue
		}

		item := items[i]
		if compoundFlags[item] && i+1 < len(items) {
			pair := item + " " + items[i+1]
			if !seen[pair] {
				seen[pair] = true
				res = append(res, item, items[i+1])
			}
			i += 2
		} else {
			if !seen[item] {
				seen[item] = true
				res = append(res, item)
			}
			i++
		}
	}
	return res
}

func (g *Generator) getModuleTargetOutputs(lib string, preferExt string) []string {
	if outs, ok := g.moduleOutputs[lib]; ok && len(outs) > 0 {
		if preferExt == ".so" || preferExt == ".a" {
			var matched []string
			for _, out := range outs {
				if strings.HasSuffix(out, preferExt) {
					matched = append(matched, out)
				}
			}
			if len(matched) > 0 {
				return matched
			}
		}
		return outs
	}

	// Predict target output from moduleMap if dependency module is not yet emitted
	if libMod, ok := g.moduleMap[lib]; ok {
		baseName := libMod.Name
		if !strings.HasPrefix(baseName, "lib") {
			baseName = "lib" + baseName
		}
		switch libMod.Type {
		case "cc_library", "cc_library_host":
			if preferExt == ".a" {
				return []string{filepath.Join(g.libDir(), baseName+".a")}
			}
			return []string{filepath.Join(g.libDir(), baseName+".so")}
		case "cc_library_shared", "cc_library_host_shared":
			return []string{filepath.Join(g.libDir(), baseName+".so")}
		case "cc_library_static", "cc_library_host_static", "cc_aconfig_library":
			return []string{filepath.Join(g.libDir(), baseName+".a")}
		case "rust_ffi", "rust_ffi_host":
			if preferExt == ".a" {
				return []string{filepath.Join(g.libDir(), baseName+".a")}
			}
			return []string{filepath.Join(g.libDir(), baseName+".so")}
		case "rust_ffi_static", "rust_ffi_host_static":
			return []string{filepath.Join(g.libDir(), baseName+".a")}
		case "rust_ffi_shared", "rust_ffi_host_shared", "rust_library_dylib", "rust_library_host_dylib", "rust_proc_macro":
			return []string{filepath.Join(g.libDir(), baseName+".so")}
		case "rust_library", "rust_library_host", "rust_library_rlib":
			if preferExt == ".a" {
				return []string{filepath.Join(g.libDir(), baseName+".a")}
			}
			return []string{filepath.Join(g.libDir(), baseName+".rlib")}
		case "rust_binary", "rust_binary_host":
			return []string{filepath.Join(g.binDir(), libMod.Name)}
		case "aidl_interface":
			if preferExt == ".a" {
				return []string{filepath.Join(g.libDir(), baseName+".a")}
			}
			return []string{filepath.Join(g.libDir(), baseName+".so")}
		case "cc_object":
			stem := libMod.GetString("stem")
			if stem == "" {
				stem = libMod.Name
			}
			if !strings.HasSuffix(stem, ".o") {
				stem += ".o"
			}
			if strings.HasPrefix(libMod.Name, "crt") || strings.HasPrefix(stem, "crt") {
				return []string{filepath.Join(g.libDir(), stem)}
			}
			return []string{filepath.Join(g.objDir(libMod.Name), stem)}
		case "cc_library_headers":
			return []string{filepath.Join(g.opts.OutDir, "headers", libMod.Name)}
		case "genrule", "gensrcs":
			if outs, ok := g.moduleOutputs[libMod.Name]; ok {
				return outs
			}
			var genOuts []string
			for _, out := range libMod.GetStringList("out") {
				genOuts = append(genOuts, filepath.Join(g.opts.OutDir, "gen", libMod.Name, out))
			}
			return genOuts
		}
	}

	// AIDL synthesized C++ / NDK targets fallback (e.g. android.hardware.foo-cpp)
	if strings.HasSuffix(lib, "-cpp") || strings.HasSuffix(lib, "-ndk") {
		cleanStem := strings.TrimPrefix(lib, "lib")
		if preferExt == ".a" {
			return []string{filepath.Join(g.libDir(), "lib"+cleanStem+".a")}
		}
		return []string{filepath.Join(g.libDir(), "lib"+cleanStem+".so")}
	}

	// Authentic platform sysroot CRT objects and prebuilts fallback
	if preferExt == ".o" || strings.HasSuffix(lib, ".o") || strings.HasPrefix(lib, "crt") {
		base := strings.TrimSuffix(lib, ".o")
		subs := dedup([]string{archLibSub(g.opts.TargetArch), "lib64", "lib"})
		if g.opts.SysrootDir != "" {
			for _, sub := range subs {
				candidate := filepath.Join(g.opts.SysrootDir, sub, base+".o")
				if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
					return []string{candidate}
				}
			}
		}
		for _, dir := range append(g.depLibDirs(), g.prebuiltLibDirs()...) {
			candidate := filepath.Join(dir, base+".o")
			if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
				return []string{candidate}
			}
		}
	}
	return nil
}

// collectLinkImplicits returns ninja implicit deps for in-tree library modules.
// shared_libs match .so outputs, static_libs & whole_static_libs match .a outputs.
func (g *Generator) collectLinkImplicits(mod *eval.EvaluatedModule) []string {
	var implicits []string

	// Shared library dependencies -> match .so
	for _, lib := range mod.GetStringList("shared_libs") {
		if outs := g.getModuleTargetOutputs(lib, ".so"); len(outs) > 0 {
			implicits = append(implicits, outs...)
		}
	}

	// Static & whole_static dependencies -> match .a
	for _, lib := range append(mod.GetStringList("static_libs"), mod.GetStringList("whole_static_libs")...) {
		if outs := g.getModuleTargetOutputs(lib, ".a"); len(outs) > 0 {
			implicits = append(implicits, outs...)
		}
	}

	// Header libraries -> phony / gen targets
	for _, hl := range mod.GetStringList("header_libs") {
		if outs := g.getModuleTargetOutputs(hl, ""); len(outs) > 0 {
			implicits = append(implicits, outs...)
		}
	}

	// Version scripts and linker scripts from ldflags
	for _, f := range mod.GetStringList("ldflags") {
		if strings.HasPrefix(f, "-Wl,--version-script=") {
			target := strings.TrimPrefix(f, "-Wl,--version-script=")
			if strings.HasPrefix(target, ":") {
				implicits = append(implicits, g.resolveReference(target)...)
			} else {
				if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(target) {
					target = filepath.Clean(filepath.Join(mod.Dir, target))
				}
				implicits = append(implicits, target)
			}
		} else if strings.HasPrefix(f, "-Wl,--script=") || strings.HasPrefix(f, "-Wl,--script,") {
			target := strings.TrimPrefix(f, "-Wl,--script=")
			target = strings.TrimPrefix(target, "-Wl,--script,")
			if strings.HasPrefix(target, ":") {
				implicits = append(implicits, g.resolveReference(target)...)
			} else {
				if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(target) {
					target = filepath.Clean(filepath.Join(mod.Dir, target))
				}
				implicits = append(implicits, target)
			}
		} else if strings.HasPrefix(f, "-Wl,-T,") || strings.HasPrefix(f, "-T") {
			target := strings.TrimPrefix(f, "-Wl,-T,")
			target = strings.TrimPrefix(target, "-T")
			if target != "" {
				if strings.HasPrefix(target, ":") {
					implicits = append(implicits, g.resolveReference(target)...)
				} else {
					if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(target) {
						target = filepath.Clean(filepath.Join(mod.Dir, target))
					}
					implicits = append(implicits, target)
				}
			}
		}
	}

	// Version scripts
	if vs := mod.GetString("version_script"); vs != "" {
		if strings.HasPrefix(vs, ":") || strings.HasPrefix(vs, "//") {
			implicits = append(implicits, g.resolveReference(vs)...)
		} else {
			vsPath := vs
			if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(vs) {
				vsPath = filepath.Clean(filepath.Join(mod.Dir, vs))
			}
			implicits = append(implicits, vsPath)
		}
	} else {
		ndkCandidates := []string{mod.Name, strings.TrimPrefix(mod.Name, "lib")}
		for _, cand := range ndkCandidates {
			if outs, ok := g.moduleOutputs[cand]; ok {
				for _, o := range outs {
					if strings.HasSuffix(o, ".version_script") {
						implicits = append(implicits, o)
					}
				}
			}
		}
	}
	// Linker scripts
	for _, ls := range mod.GetStringList("linker_scripts") {
		lsPath := ls
		if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(ls) {
			lsPath = filepath.Clean(filepath.Join(mod.Dir, ls))
		}
		implicits = append(implicits, lsPath)
	}

	return dedup(implicits)
}

// staticArchiveFor decides whether a static_libs entry can be linked as an
// explicit archive (-l:libfoo.a). Soong links static_libs as archives; plain
// -lfoo lets the linker prefer a same-named shared library (possibly from the
func sanitizeLibName(lib string) string {
	clean := strings.TrimPrefix(lib, "lib")
	if idx := strings.Index(clean, "#"); idx != -1 {
		clean = clean[:idx]
	}
	if clean == "sqlite" {
		clean = "sqlite3"
	}
	if clean == "crypto_static" {
		clean = "crypto"
	}
	if clean == "protobuf-cpp-full" || clean == "protobuf-cpp-full-ndk" {
		clean = "protobuf"
	} else if clean == "protobuf-cpp-lite" || clean == "protobuf-cpp-lite-ndk" {
		clean = "protobuf-lite"
	}
	return clean
}

// host system or another -L path) whose version script may hide the symbols
// the consumer needs. The rewrite only happens when an archive is actually
// resolvable (in-graph static variant or on a linker search path); otherwise
// the historical -lfoo fallback is preserved.
func (g *Generator) staticArchiveFor(lib string, mod *eval.EvaluatedModule) (string, bool) {
	clean := sanitizeLibName(lib)
	fileName := "lib" + clean + ".a"
	candidates := []string{lib, "lib" + lib, clean, strings.TrimSuffix(fileName, ".a")}

	haveArchive := false
	for _, cand := range candidates {
		if outs, ok := g.moduleOutputs[cand]; ok {
			for _, o := range outs {
				if strings.HasSuffix(o, ".a") {
					haveArchive = true
					break
				}
			}
		}
		if strings.HasSuffix(cand, "-cpp") || strings.HasSuffix(cand, "-ndk") {
			base := cand
			if strings.HasSuffix(base, "-cpp") {
				base = strings.TrimSuffix(base, "-cpp")
			} else {
				base = strings.TrimSuffix(base, "-ndk")
			}
			base = strings.TrimPrefix(base, "lib")
			if idx := strings.Index(base, "-V"); idx != -1 {
				base = base[:idx]
			}
			if baseMod, ok := g.moduleMap[base]; ok && baseMod.Type == "aidl_interface" {
				haveArchive = true
			}
		}
		libMod, ok := g.moduleMap[cand]
		if !ok {
			continue
		}
		switch libMod.Type {
		case "cc_library", "cc_library_host", "art_cc_library":
			if libMod.WithVariant("static").IsEnabled() && len(g.ResolveSrcs(libMod.WithVariant("static"))) > 0 {
				haveArchive = true
			}
		case "cc_library_static", "cc_library_host_static", "cc_aconfig_library", "art_cc_library_static":
			if len(g.ResolveSrcs(libMod.WithVariant("static"))) > 0 {
				haveArchive = true
			}
		case "rust_ffi", "rust_ffi_static", "rust_ffi_host", "rust_ffi_host_static":
			haveArchive = true
		case "aidl_interface":
			haveArchive = true
		}
	}

	// Prebuilt archive on one of the linker search paths.
	dirs := []string{g.libDir()}
	dirs = append(dirs, g.prebuiltLibDirs()...)
	dirs = append(dirs, g.depLibDirs()...)
	dirs = append(dirs, linkerSearchDirs(mod.GetStringList("ldflags"))...)
	dirs = append(dirs, linkerSearchDirs(g.opts.ExtraLdflags)...)
	dirs = append(dirs, linkerSearchDirs(strings.Fields(os.Getenv("LDFLAGS")))...)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, fileName)); err == nil && !fi.IsDir() {
			haveArchive = true
		}
	}
	if haveArchive {
		return fileName, true
	}
	return "", false
}

func linkerSearchDirs(flags []string) []string {
	var dirs []string
	for _, f := range flags {
		if strings.HasPrefix(f, "-L") {
			if d := strings.TrimPrefix(f, "-L"); d != "" {
				dirs = append(dirs, d)
			}
		}
	}
	return dirs
}

// resolveLinkerArgs implements the dependency-check bypass:
// shared_libs and static_libs are mapped directly to -l flags and prebuilt paths.
func (g *Generator) resolveLinkerArgs(mod *eval.EvaluatedModule) (ldflags []string, libs []string) {
	cliLdflags := g.opts.CliLdflags
	if len(cliLdflags) == 0 && len(g.opts.EnvLdflags) == 0 {
		cliLdflags = g.opts.ExtraLdflags
	}
	envLdflags := g.opts.EnvLdflags

	extractLdFlags := func(flags []string) (dirs []string, other []string) {
		for i := 0; i < len(flags); i++ {
			f := flags[i]
			if f == "-L" {
				if i+1 < len(flags) && flags[i+1] != "" && !strings.HasPrefix(flags[i+1], "-") {
					dirs = append(dirs, "-L"+flags[i+1])
					i++
					continue
				}
			}
			if strings.HasPrefix(f, "-L") {
				dirs = append(dirs, f)
			} else {
				other = append(other, f)
			}
		}
		return dirs, other
	}

	userLdDirs, userLdOther := extractLdFlags(cliLdflags)
	envLdDirs, envLdOther := extractLdFlags(envLdflags)
	bpLdDirs, bpLdOther := extractLdFlags(mod.GetStringList("ldflags"))

	allLdflagsForCheck := append(append(append([]string{}, bpLdOther...), userLdOther...), envLdOther...)

	// 1. Library search directories (-L)
	// User explicit -L search directories go first so user libraries take absolute search precedence.
	var ldDirs []string
	ldDirs = append(ldDirs, userLdDirs...)
	ldDirs = append(ldDirs, bpLdDirs...)
	ldDirs = append(ldDirs, envLdDirs...)

	if pbDirs := g.prebuiltLibDirs(); len(pbDirs) > 0 {
		for _, pbDir := range pbDirs {
			ldDirs = append(ldDirs, "-L"+pbDir)
		}
	} else {
		ldDirs = append(ldDirs, "-L"+g.libDir())
	}

	var sysrootFlags []string
	if !g.isHostModule(mod) {
		if g.opts.SysrootDir != "" {
			for _, sub := range []string{archLibSub(g.opts.TargetArch), "lib64", "lib"} {
				sysLib := filepath.Join(g.opts.SysrootDir, sub)
				if fi, err := os.Stat(sysLib); (err == nil && fi.IsDir()) || g.opts.AllowMissingDeps {
					sysrootFlags = append(sysrootFlags, "-L"+sysLib, "-B"+sysLib)
					break
				}
			}
		}
		for _, depLib := range g.depLibDirs() {
			sysrootFlags = append(sysrootFlags, "-L"+depLib)
			if g.opts.NDKDir == "" && hasCrtObjects(depLib) {
				sysrootFlags = append(sysrootFlags, "-B"+depLib)
			}
		}
		if g.opts.NDKDir == "" {
			for _, pbDir := range g.prebuiltLibDirs() {
				if hasCrtObjects(pbDir) {
					sysrootFlags = append(sysrootFlags, "-B"+pbDir)
				}
			}
		}
	}

	// VNDK shared library search paths (if enabled)
	var vndkLibDirs []string
	if g.opts.Vndk {
		vndkLibDirs = append(vndkLibDirs, g.discoverVndkLibDirs()...)
	}

	// Auto-detect library paths for dependencies from TopDir (ANDROID_BUILD_TOP)
	var topLibDirs []string
	topModules := g.GetTopDirModules()
	allLibs := append(mod.GetStringList("shared_libs"), mod.GetStringList("static_libs")...)
	allLibs = append(allLibs, mod.GetStringList("whole_static_libs")...)
	for _, lib := range allLibs {
		candidates := []string{lib, "lib" + lib, strings.TrimPrefix(lib, "lib")}
		for _, cand := range candidates {
			if dir, ok := topModules[cand]; ok {
				sub := archLibSub(g.opts.TargetArch)
				subDirs := []string{sub, filepath.Join("out", sub)}
				for _, sd := range subDirs {
					lpath := filepath.Join(dir, sd)
					if fi, err := os.Stat(lpath); err == nil && fi.IsDir() {
						topLibDirs = append(topLibDirs, "-L"+lpath)
					}
				}
				break
			}
		}
	}

	// Assemble search paths: user -L directories strictly at the front
	ldflags = append(ldflags, ldDirs...)
	ldflags = append(ldflags, sysrootFlags...)
	ldflags = append(ldflags, vndkLibDirs...)
	ldflags = append(ldflags, topLibDirs...)

	// 2. Base linker flags and options
	var baseFlags []string
	baseFlags = append(baseFlags, bpLdOther...)

	if !g.isHostModule(mod) {
		baseFlags = append(baseFlags, g.archCodegenFlags()...)
		baseFlags = append(baseFlags, g.crossTargetFlags()...)

		// Global Android relocation packing for API >= 30 (SHT_RELR) or API >= 28 (ANDROID_RELR)
		isPureStatic := (mod.Type == "cc_binary" || mod.Type == "cc_binary_host") &&
			(mod.GetBool("static_executable") || mod.GetBool("force_static_executable")) &&
			!hasSharedFlag(allLdflagsForCheck)

		if !isPureStatic {
			hasPackRelocs := false
			for _, f := range allLdflagsForCheck {
				if strings.HasPrefix(f, "-Wl,--pack-dyn-relocs=") {
					hasPackRelocs = true
					break
				}
			}
			if !hasPackRelocs {
				packProp := mod.GetString("pack_relocations")
				if packProp != "none" && packProp != "false" {
					targetApi := g.opts.APILevel
					if targetApi <= 0 {
						targetApi = 34
					}
					if targetApi >= 30 {
						baseFlags = append(baseFlags, "-Wl,--pack-dyn-relocs=android+relr")
					} else if targetApi >= 28 {
						baseFlags = append(baseFlags, "-Wl,--pack-dyn-relocs=android")
					}
				}
			}
		}
	} else if g.opts.ClangCxxPath != "" {
		clangHostLib := filepath.Join(filepath.Dir(filepath.Dir(g.opts.ClangCxxPath)), "lib", "x86_64-unknown-linux-gnu")
		if fi, err := os.Stat(clangHostLib); err == nil && fi.IsDir() {
			baseFlags = append(baseFlags, "-stdlib=libc++", "-L"+clangHostLib, "-Wl,-rpath,"+clangHostLib)
		}
	}

	// Soong semantics for the C++ runtime: `stl: "none"` means the module must
	// not link a standard library. bp2ninja never adds -lc++ itself, the clang++
	// driver does, so the property can only be honoured by suppressing that
	// default. Without this, libc, libm, libdl and ld-android (all stl: none in
	// bionic) record a NEEDED entry for a C++ runtime they do not use.
	if g.opts.HonorStl && !g.isHostModule(mod) {
		switch mod.GetString("stl") {
		case "none":
			baseFlags = append(baseFlags, "-nostdlib++")
		case "libc++_static":
			baseFlags = append(baseFlags, "-static-libstdc++")
		}
	}

	// An explicitly empty system_shared_libs means "link no system libraries at
	// all" (that is what keeps ld-android.so free of NEEDED entries). The driver
	// adds -lc -ldl -lm regardless, so they are suppressed with -nostdlib. This
	// is opt-in: it also drops the compiler builtins, which some modules need.
	if g.opts.HonorSysLibs && !g.isHostModule(mod) {
		if raw, ok := mod.Properties["system_shared_libs"]; ok {
			if list, isList := raw.([]interface{}); isList && len(list) == 0 {
				baseFlags = append(baseFlags, "-nostdlib")
			}
		}
	}

	// Shared library dependencies mapped directly without source verification
	for _, lib := range mod.GetStringList("shared_libs") {
		clean := sanitizeLibName(lib)
		if clean == "c++fs" {
			continue
		}
		libs = append(libs, "-l"+clean)
	}

	// Static library dependencies
	for _, lib := range mod.GetStringList("static_libs") {
		clean := sanitizeLibName(lib)
		if clean == "c++fs" {
			continue
		}
		if archive, ok := g.staticArchiveFor(lib, mod); ok {
			libs = append(libs, "-l:"+archive)
		} else {
			libs = append(libs, "-l"+clean)
		}
	}

	for _, lib := range mod.GetStringList("whole_static_libs") {
		clean := sanitizeLibName(lib)
		if clean == "c++fs" {
			continue
		}
		libs = append(libs, "-Wl,--whole-archive", "-l"+clean, "-Wl,--no-whole-archive")
	}

	// Implicit C++ protobuf runtime when a module defines .proto sources with proto.type
	if protoProps := mod.GetMap("proto"); protoProps != nil && len(g.protoHeaders[mod.Name]) > 0 {
		protoType, _ := protoProps["type"].(string)
		if protoType == "lite" || protoType == "full" {
			targetProtoLib := "libprotobuf-cpp-" + protoType
			alreadyLinked := false
			for _, lib := range allLibs {
				if lib == targetProtoLib || lib == "libprotobuf" || lib == "libprotobuf-lite" {
					alreadyLinked = true
					break
				}
			}
			if !alreadyLinked {
				if isStatic, _ := protoProps["static"].(bool); isStatic {
					libs = append(libs, "-l:"+targetProtoLib+".a")
				} else if g.isHostModule(mod) {
					if protoType == "full" {
						libs = append(libs, "-lprotobuf")
					} else {
						libs = append(libs, "-lprotobuf-lite")
					}
				} else {
					libs = append(libs, "-lprotobuf-cpp-"+protoType)
				}
			}
		}
	}

	// Version script support
	for i, f := range baseFlags {
		if strings.HasPrefix(f, "-Wl,--version-script=:") {
			ref := strings.TrimPrefix(f, "-Wl,--version-script=")
			resolved := g.resolveReference(ref)
			if len(resolved) > 0 {
				baseFlags[i] = "-Wl,--version-script=" + resolved[0]
			}
		}
	}
	hasVersionScript := false
	for _, f := range append(baseFlags, userLdOther...) {
		if strings.HasPrefix(f, "-Wl,--version-script=") {
			hasVersionScript = true
			break
		}
	}
	if vs := mod.GetString("version_script"); vs != "" {
		vsPath := vs
		if strings.HasPrefix(vs, ":") || strings.HasPrefix(vs, "//") {
			resolved := g.resolveReference(vs)
			if len(resolved) > 0 {
				vsPath = resolved[0]
			}
		} else if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(vs) {
			vsPath = filepath.Clean(filepath.Join(mod.Dir, vs))
		}
		baseFlags = append(baseFlags, "-Wl,--version-script="+vsPath)
		hasVersionScript = true
	}
	if !hasVersionScript {
		ndkCandidates := []string{mod.Name, strings.TrimPrefix(mod.Name, "lib")}
		for _, cand := range ndkCandidates {
			if outs, ok := g.moduleOutputs[cand]; ok {
				for _, o := range outs {
					if strings.HasSuffix(o, ".version_script") {
						baseFlags = append(baseFlags, "-Wl,--version-script="+o)
						hasVersionScript = true
						break
					}
				}
			}
			if hasVersionScript {
				break
			}
		}
	}

	// Linker script support (e.g. -T<script>)
	for _, ls := range mod.GetStringList("linker_scripts") {
		lsPath := ls
		if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(ls) {
			lsPath = filepath.Clean(filepath.Join(mod.Dir, ls))
		}
		baseFlags = append(baseFlags, "-T"+lsPath)
	}

	// Prefix mode injects RUNTIME library discovery only: link edges gain
	// rpath flags so the linked artifacts find their shared libraries — and
	// libc — once deployed under the prefix. <prefix>/<libsub> is the global
	// runtime install location; $$ORIGIN/../<libsub> (ninja-escaped so the
	// shell receives $ORIGIN; shellJoin single-quotes the token) works
	// wherever the bin/+lib<sub>/ pair sits. Build-time -L search above is
	// exactly the pre--prefix behavior, and nothing is staged or installed:
	// build outputs always stay in out/.
	if g.prefixMode() {
		baseFlags = append(baseFlags,
			"-Wl,-rpath,"+filepath.Join(g.opts.Prefix, g.prefixLibSub()),
			"-Wl,-rpath,$$ORIGIN/../"+g.prefixLibSub(),
		)
	}

	baseFlags = append(baseFlags, envLdOther...)

	// Filter out any exact duplicate of userLdOther from earlier flags so user flags strictly reside at the end
	userOtherSet := make(map[string]bool, len(userLdOther))
	for _, f := range userLdOther {
		userOtherSet[f] = true
	}
	var filteredBase []string
	for _, f := range baseFlags {
		if !userOtherSet[f] {
			filteredBase = append(filteredBase, f)
		}
	}
	ldflags = append(ldflags, filteredBase...)
	ldflags = append(ldflags, userLdOther...)

	return dedup(ldflags), libs
}

// prebuiltArchive returns an archive for name found in one of the -prebuilt-libs
// payloads, for members whose graph output is never produced (imported prebuilts).
func (g *Generator) prebuiltArchive(name string) string {
	libName := name
	if !strings.HasPrefix(libName, "lib") {
		libName = "lib" + libName
	}
	for _, dir := range filepath.SplitList(g.opts.PrebuiltLibDir) {
		if dir == "" {
			continue
		}
		// An APEX payload is mounted under its package id (<mount>/<pkgid>/lib64),
		// so the archive can also sit one level below the mount root.
		dirs := []string{dir}
		if nested, err := filepath.Glob(filepath.Join(dir, "*")); err == nil {
			dirs = append(dirs, nested...)
		}
		for _, base := range dirs {
			for _, sub := range []string{"", archLibSub(g.opts.TargetArch), "lib64", "lib"} {
				for _, ext := range []string{".a", ".rlib"} {
					cand := filepath.Join(base, sub, libName+ext)
					if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
						return cand
					}
				}
			}
		}
	}
	return ""
}

// isKnownModule reports whether name maps to a module the graph knows about, even
// when that module produces no archive of its own.
func (g *Generator) isKnownModule(name string) bool {
	if i := strings.LastIndex(name, ":"); i >= 0 {
		name = name[i+1:]
	}
	if _, ok := g.moduleOutputs[name]; ok {
		return true
	}
	if _, ok := g.moduleOutputs["lib"+name]; ok {
		return true
	}
	return false
}

// moduleHasNoOutputs reports whether the graph knows the module but gives it no
// outputs at all (a source-less static library). Only then is an empty archive
// the correct representation; a module that does produce an archive must never be
// silently replaced by one.
func (g *Generator) moduleHasNoOutputs(name string) bool {
	if i := strings.LastIndex(name, ":"); i >= 0 {
		name = name[i+1:]
	}
	for _, key := range []string{name, "lib" + name} {
		if outs, ok := g.moduleOutputs[key]; ok {
			return len(outs) == 0
		}
	}
	return false
}

func (g *Generator) buildMRICommand(output string, objects []string, archives []string) string {
	var parts []string
	parts = append(parts, "CREATE "+output)
	for _, o := range objects {
		parts = append(parts, "ADDMOD "+o)
	}
	for _, a := range archives {
		parts = append(parts, "ADDLIB "+a)
	}
	parts = append(parts, "SAVE", "END")
	script := strings.Join(parts, "\\n")
	arTool := g.opts.ArPath
	if arTool == "" {
		arTool = "ar"
	}
	return fmt.Sprintf("rm -f %s && printf '%s\\n' | %s -M", output, script, arTool)
}

// pickArchiveOutput returns the archive a module contributes to an MRI script.
// A Rust library target produces an .rlib, which is an ar archive too, so it can
// be handed to ADDLIB exactly like a .a (API 37's libicu4x_bionic is an rlib
// while libc still lists it in whole_static_libs).
func pickArchiveOutput(outs []string) string {
	for _, suffix := range []string{".a", ".rlib"} {
		for _, o := range outs {
			if strings.HasSuffix(o, suffix) {
				return o
			}
		}
	}
	return ""
}

func (g *Generator) resolveStaticLibPath(name string) string {
	if outs, ok := g.moduleOutputs[name]; ok {
		if o := pickArchiveOutput(outs); o != "" {
			return o
		}
	}
	// A Soong label ("//external/llvm-libc:llvmlibc") names a module, not a
	// file: its archive is libdir/lib<module>.a. Building a path out of the
	// label itself invents directories that never exist.
	if i := strings.LastIndex(name, ":"); i >= 0 {
		name = name[i+1:]
		if outs, ok := g.moduleOutputs[name]; ok {
			if o := pickArchiveOutput(outs); o != "" {
				return o
			}
		}
	}
	libName := name
	if !strings.HasPrefix(libName, "lib") {
		libName = "lib" + libName
	}

	// Check if the prebuilt archive exists in the sysroot or DepRoots
	var candidates []string
	if g.opts.SysrootDir != "" {
		for _, sub := range []string{archLibSub(g.opts.TargetArch), "lib64", "lib"} {
			candidates = append(candidates, filepath.Join(g.opts.SysrootDir, sub, libName+".a"))
			candidates = append(candidates, filepath.Join(g.opts.SysrootDir, "usr", sub, libName+".a"))
		}
	}
	for _, depLib := range g.depLibDirs() {
		candidates = append(candidates, filepath.Join(depLib, libName+".a"))
	}
	for _, cand := range candidates {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}

	// -prebuilt-libs DIR points at a dependency payload that carries the archive
	// (property_service, libbase, libasync_safe, ...). Soong links those
	// libraries straight from the dependency tree, so an MRI input must resolve
	// there instead of defaulting to a file nobody ever creates in out/lib64.
	// -prebuilt-libs may name several payloads, separated like a PATH list.
	for _, dir := range filepath.SplitList(g.opts.PrebuiltLibDir) {
		if dir == "" {
			continue
		}
		for _, sub := range []string{"", archLibSub(g.opts.TargetArch), "lib64", "lib"} {
			cand := filepath.Join(dir, sub, libName+".a")
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				return cand
			}
		}
	}

	return filepath.Join(g.libDir(), libName+".a")
}

func (g *Generator) generateCcObject(mod *eval.EvaluatedModule) ([]string, error) {
	stem := mod.GetString("stem")
	if stem == "" {
		stem = mod.Name
	}
	if !strings.HasSuffix(stem, ".o") {
		stem += ".o"
	}
	target := filepath.Join(g.objDir(mod.Name), stem)

	objs, err := g.compileCcSourcesWithSuffix(mod, ".src")
	if err != nil {
		return nil, err
	}

	var additionalObjs []string
	for _, dep := range mod.GetStringList("objs") {
		if outs, ok := g.moduleOutputs[dep]; ok && len(outs) > 0 {
			additionalObjs = append(additionalObjs, outs...)
		} else {
			depStem := dep
			if !strings.HasSuffix(depStem, ".o") {
				depStem += ".o"
			}
			objCandidate := filepath.Join(g.objDir(dep), depStem)
			if g.opts.AllowMissingDeps {
				g.emitPhonyIfNeeded(objCandidate)
			}
			additionalObjs = append(additionalObjs, objCandidate)
		}
	}
	allObjs := append(objs, additionalObjs...)

	if len(allObjs) == 0 {
		if g.opts.AllowMissingDeps {
			g.emitPhonyIfNeeded(target)
			return []string{target}, nil
		}
		return nil, nil
	}

	prefix := mod.GetString("prefix_symbols")
	objLinkTarget := target
	if prefix != "" {
		objLinkTarget = filepath.Join(g.objDir(mod.Name), stem+".unprefixed")
	}

	if len(allObjs) == 1 {
		if allObjs[0] != objLinkTarget {
			if err := g.nw.Build(ninja.BuildEdge{
				Outputs: []string{objLinkTarget},
				Rule:    "copy",
				Inputs:  []string{allObjs[0]},
			}); err != nil {
				return nil, err
			}
		}
	} else {
		vars := map[string]string{}
		ldflags := mod.GetStringList("ldflags")
		if len(ldflags) > 0 {
			vars["ldflags"] = shellJoin(ldflags)
		}
		if err := g.nw.Build(ninja.BuildEdge{
			Outputs:   []string{objLinkTarget},
			Rule:      "partial_link",
			Inputs:    allObjs,
			Variables: vars,
		}); err != nil {
			return nil, err
		}
	}

	if prefix != "" {
		if err := g.nw.Build(ninja.BuildEdge{
			Outputs: []string{target},
			Rule:    "prefix_symbols",
			Inputs:  []string{objLinkTarget},
			Variables: map[string]string{
				"prefix": prefix,
			},
		}); err != nil {
			return nil, err
		}
	}

	isCrt := strings.HasPrefix(mod.Name, "crt") || strings.HasPrefix(stem, "crt")
	if isCrt {
		libTarget := filepath.Join(g.libDir(), stem)
		if libTarget != target {
			if err := g.nw.Build(ninja.BuildEdge{
				Outputs: []string{libTarget},
				Rule:    "copy",
				Inputs:  []string{target},
			}); err != nil {
				return nil, err
			}
		}
		return []string{libTarget}, nil
	}

	return []string{target}, nil
}

func (g *Generator) generateNdkLibrary(mod *eval.EvaluatedModule) ([]string, error) {
	symbolFile := mod.GetString("symbol_file")
	if symbolFile == "" {
		return nil, nil
	}
	if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(symbolFile) {
		symbolFile = filepath.Clean(filepath.Join(mod.Dir, symbolFile))
	}

	vsOut := filepath.Join(g.opts.OutDir, "gen", mod.Name, mod.Name+".version_script")

	cmd := fmt.Sprintf(
		"mkdir -p %s && sed -E '/^[[:space:]]*#/d; s/#.*$$//; s/[[:space:]]+$$//; s/[[:space:]]+;[[:space:]]*$$/;/' %s > %s",
		filepath.Dir(vsOut), symbolFile, vsOut,
	)

	err := g.nw.Build(ninja.BuildEdge{
		Outputs:   []string{vsOut},
		Rule:      "gen_version_script",
		Inputs:    []string{symbolFile},
		Variables: map[string]string{"cmd": cmd},
	})
	if err != nil {
		return nil, err
	}

	return []string{vsOut}, nil
}

func hasAnyFlag(targets []string, flagSets ...[]string) bool {
	targetSet := make(map[string]bool, len(targets))
	for _, t := range targets {
		targetSet[t] = true
	}
	for _, fs := range flagSets {
		for _, f := range fs {
			if targetSet[f] {
				return true
			}
		}
	}
	return false
}

func hasCrtObjects(dir string) bool {
	for _, name := range []string{"crtbegin_so.o", "crtbegin_dynamic.o"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}
