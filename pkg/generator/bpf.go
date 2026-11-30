package generator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"bp2ninja/pkg/eval"
	"bp2ninja/pkg/ninja"
)

// generateBpf implements the upstream `bpf` module type (build/soong/bpf):
// each source is compiled to a BPF ELF object with `clang --target=bpf`
// against the Bionic UAPI headers, optionally stripped of BTF relocation
// sections (default), and staged under out/etc/bpf[/sub_dir].
// The objects are consumed by APEX payloads (e.g. Connectivity/tethering).
func (g *Generator) generateBpf(mod *eval.EvaluatedModule) ([]string, error) {
	srcs := g.ResolveSrcs(mod)
	if len(srcs) == 0 {
		if g.opts.AllowMissingDeps {
			target := filepath.Join(g.opts.OutDir, "gen", mod.Name, mod.Name+".stamp")
			g.emitPhonyIfNeeded(target)
			return []string{target}, nil
		}
		return nil, nil
	}

	// btf defaults to true in upstream Soong
	btf := true
	if v, ok := mod.Properties["btf"].(bool); ok {
		btf = v
	}

	api := g.opts.APILevel
	if api <= 0 {
		api = 34
	}
	// Canonical BPF cflags mirrored from build/soong/bpf/bpf.go
	cflags := []string{
		"-nostdlibinc",
		"-no-canonical-prefixes",
		"-O2", "-Wall", "-Wextra",
		fmt.Sprintf("-D__ANDROID_API__=%d", api),
		fmt.Sprintf("-D__ANDROID_MIN_SDK_VERSION__=%d", api),
		"-isystembionic/libc/include",
		"-isystembionic/libc/kernel/uapi",
		"-isystembionic/libc/kernel/uapi/asm-arm64",
		"-isystembionic/libc/kernel/android/uapi",
		"-Ipackages/modules/Connectivity/bpf/headers/include",
		"-Isystem/core/libcutils/include",
		"-I" + modDirOrDot(mod.Dir),
	}
	triple := "x86_64-linux-android"
	switch g.opts.TargetArch {
	case "arm64", "aarch64":
		triple = "aarch64-linux-android"
	case "arm":
		triple = "arm-linux-androideabi"
	case "x86":
		triple = "i686-linux-android"
	case "riscv64":
		triple = "riscv64-linux-android"
	}

	bpfInc := "staticlibs/native/bpf_headers/include"
	if fi, err := os.Stat(filepath.Join(g.opts.BpDir, bpfInc)); err == nil && fi.IsDir() {
		cflags = append(cflags, "-I"+bpfInc, "-I"+filepath.Join(bpfInc, "bpf"))
	} else if fi, err := os.Stat(bpfInc); err == nil && fi.IsDir() {
		cflags = append(cflags, "-I"+bpfInc, "-I"+filepath.Join(bpfInc, "bpf"))
	}
	if fi, err := os.Stat(filepath.Join(g.opts.BpDir, "bpf_progs")); err == nil && fi.IsDir() {
		cflags = append(cflags, "-Ibpf_progs")
	} else if fi, err := os.Stat("bpf_progs"); err == nil && fi.IsDir() {
		cflags = append(cflags, "-Ibpf_progs")
	}

	if g.opts.SysrootDir != "" {
		cflags = append(cflags,
			"-I"+filepath.Join(g.opts.SysrootDir, "include"),
			"-I"+filepath.Join(g.opts.SysrootDir, "usr", "include"),
			"-I"+filepath.Join(g.opts.SysrootDir, "usr", "include", triple),
		)
	} else if g.opts.NDKDir != "" {
		cflags = append(cflags,
			"-I"+filepath.Join(g.opts.NDKDir, "toolchains/llvm/prebuilt/linux-x86_64/sysroot/usr/include"),
			"-I"+filepath.Join(g.opts.NDKDir, "toolchains/llvm/prebuilt/linux-x86_64/sysroot/usr/include", triple),
		)
	}
	// Platform bpf headers come from whatever the build provides as prebuilts.
	for _, root := range g.extraPrebuiltIncludeRoots() {
		cflags = append(cflags, "-I"+root, "-I"+filepath.Join(root, "bpf"))
	}
	for _, dir := range mod.GetStringList("local_include_dirs") {
		incPath := dir
		if mod.Dir != "" && mod.Dir != "." && !filepath.IsAbs(dir) {
			incPath = filepath.Clean(filepath.Join(mod.Dir, dir))
		}
		cflags = append(cflags, "-I"+incPath)
	}
	for _, dir := range mod.GetStringList("include_dirs") {
		incPath := dir
		if g.opts.TopDir != "" && g.opts.TopDir != "." && !filepath.IsAbs(dir) {
			incPath = filepath.Join(g.opts.TopDir, dir)
		}
		cflags = append(cflags, "-I"+incPath)
	}
	cflags = append(cflags, mod.GetStringList("cflags")...)
	cflags = append(cflags, g.opts.ExtraCflags...)
	if btf {
		cflags = append(cflags, "-g", "-fdebug-prefix-map=/proc/self/cwd=")
	}
	cflags = dedup(cflags)

	installDir := filepath.Join(g.opts.OutDir, "etc", "bpf")
	if sub := mod.GetString("sub_dir"); sub != "" {
		installDir = filepath.Join(installDir, sub)
	}

	objDir := g.objDir(mod.Name + ".bpf")
	var outputs []string
	for _, src := range srcs {
		base := filepath.Base(src)
		if strings.ContainsRune(base, '_') {
			fmt.Fprintf(os.Stderr, "warning: bpf module %s: invalid character '_' in source name %s (upstream Soong rejects this)\n", mod.Name, base)
		}
		obj := filepath.Join(objDir, strings.TrimSuffix(base, filepath.Ext(base))+".o")

		_ = g.nw.Build(ninja.BuildEdge{
			Outputs:   []string{obj},
			Rule:      "bpf_compile",
			Inputs:    []string{src},
			Variables: map[string]string{"cflags": shellJoin(cflags)},
		})

		out := obj
		staged := filepath.Join(installDir, filepath.Base(obj))
		if btf {
			// Strip BTF relocation sections like upstream llvm-strip rule.
			_ = g.nw.Build(ninja.BuildEdge{
				Outputs: []string{staged},
				Rule:    "bpf_strip",
				Inputs:  []string{obj},
			})
		} else {
			_ = g.nw.Build(ninja.BuildEdge{
				Outputs: []string{staged},
				Rule:    "copy",
				Inputs:  []string{obj},
			})
		}
		out = staged
		outputs = append(outputs, out)
	}
	return outputs, nil
}

func modDirOrDot(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}
