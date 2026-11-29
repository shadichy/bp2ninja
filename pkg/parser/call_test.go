package parser

import (
	"strings"
	"testing"
)

// Soong uses select(release_flag(...), {...}) in Android.bp; the parser must
// accept the call syntax and reduce it to the branch this build uses.
func TestParseSelectReleaseFlag(t *testing.T) {
	bp := `
cc_defaults {
    name: "defaults",
    cflags: select(release_flag("RELEASE_LARGE_SYSTEM_PROPERTY_NODE"), {
        true: ["-DLARGE_SYSTEM_PROPERTY_NODE=1"],
        default: [],
    }),
}
`
	scope := NewScope(nil)
	if _, errs := ParseAndEval("Android.bp", strings.NewReader(bp), scope); len(errs) > 0 {
		t.Fatalf("unexpected parse errors: %v", errs)
	}
}

func TestParseSelectBoolVariable(t *testing.T) {
	bp := `
cc_defaults {
    name: "defaults",
    enabled: select(soong_config_bool_variable("ANDROID", "flag"), {
        true: true,
        default: false,
    }),
}
`
	scope := NewScope(nil)
	if _, errs := ParseAndEval("Android.bp", strings.NewReader(bp), scope); len(errs) > 0 {
		t.Fatalf("unexpected parse errors: %v", errs)
	}
}

func TestParseUnknownCallIsReported(t *testing.T) {
	bp := `
cc_defaults {
    name: "defaults",
    cflags: not_a_soong_function("x"),
}
`
	scope := NewScope(nil)
	if _, errs := ParseAndEval("Android.bp", strings.NewReader(bp), scope); len(errs) == 0 {
		t.Fatal("expected an error for an unsupported function call")
	}
}
