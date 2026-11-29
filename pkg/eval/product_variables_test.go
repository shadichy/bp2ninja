package eval

import (
	"strings"
	"testing"

	"bp2ninja/pkg/parser"
)

const productVarBp = `
cc_defaults {
    name: "allocator_defaults",
    whole_static_libs: ["libscudo"],
    cflags: ["-DUSE_SCUDO"],
    product_variables: {
        malloc_low_memory: {
            cflags: ["-UUSE_SCUDO"],
            whole_static_libs: ["libjemalloc5"],
            exclude_static_libs: ["libscudo"],
        },
    },
}

cc_library_static {
    name: "libc_bionic",
    defaults: ["allocator_defaults"],
    srcs: ["main.cpp"],
}
`

func evalProductVars(t *testing.T, vars map[string]string) *EvaluatedModule {
	t.Helper()
	ctx := NewContext(nil, "x86_64")
	ctx.ProductVariables = vars
	ast, errs := parser.Parse("Android.bp", strings.NewReader(productVarBp), parser.NewScope(nil))
	if len(errs) > 0 {
		t.Fatalf("Parse error: %v", errs)
	}
	if err := ctx.EvalFileInDir(ast, ""); err != nil {
		t.Fatalf("EvalFileInDir failed: %v", err)
	}
	for _, m := range ctx.Modules {
		if m.Name == "libc_bionic" {
			return m
		}
	}
	t.Fatal("libc_bionic not evaluated")
	return nil
}

func TestProductVariableUndeclaredKeepsBase(t *testing.T) {
	mod := evalProductVars(t, map[string]string{})
	if got := mod.GetStringList("whole_static_libs"); len(got) != 1 || got[0] != "libscudo" {
		t.Fatalf("undeclared product variable changed libs: %v", got)
	}
}

func TestProductVariableDeclaredSwapsAllocator(t *testing.T) {
	mod := evalProductVars(t, map[string]string{"malloc_low_memory": "true"})
	// The block adds libjemalloc5 and excludes libscudo, so only jemalloc remains.
	libs := mod.GetStringList("whole_static_libs")
	if len(libs) != 1 || libs[0] != "libjemalloc5" {
		t.Fatalf("whole_static_libs = %v, want [libjemalloc5]", libs)
	}
	if _, leftover := mod.Properties["exclude_static_libs"]; leftover {
		t.Fatal("exclude_static_libs should be consumed, not stored")
	}
	if _, leftover := mod.Properties["product_variables"]; leftover {
		t.Fatal("product_variables block was not expanded")
	}
}
