package engine

import (
	"strings"
	"testing"
)

func TestLogReasons(t *testing.T) {
	const phases = "=======================<phase: configure >===\n=======================<phase: build >===\n"
	for line, want := range map[string]string{
		phases + "make: no system rules (sys.mk).": "build",
		phases + "ld: error: duplicate symbol: x":  "build",
		"configure: error: missing lib\n" + phases: "configure_error",
	} {
		if got := failureReason(strings.NewReader(line)); got != want {
			t.Errorf("%s: got %s want %s", line, got, want)
		}
	}
	for line, want := range map[string]string{"configure: error: missing lib\nChecksum mismatch": "configure_error", "[00:01:02] ld: error: duplicate symbol: x": "duplicate_symbol", "Error: shared library \"x\" does not exist": "LIB_DEPENDS", "Checksum mismatch": "checksum", "unknown": "???"} {
		if got := failureReason(strings.NewReader(line)); got != want {
			t.Errorf("%s: got %s want %s", line, got, want)
		}
	}
}
