package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCLIHelpAndExitCodes(t *testing.T) {
	for _, args := range [][]string{{}, {"-h"}, {"--help"}, {"help"}, {"serve", "--help"}} {
		var out, errBuf bytes.Buffer
		code := run(args, &out, &errBuf)
		if code != 0 {
			t.Fatalf("args=%v got code=%d stderr=%q", args, code, errBuf.String())
		}
		if !strings.Contains(out.String(), "multi-egress-gateway") || !strings.Contains(out.String(), "apply-netns") {
			t.Fatalf("args=%v missing usage text: %q", args, out.String())
		}
	}

	var out, errBuf bytes.Buffer
	if code := run([]string{"bogus"}, &out, &errBuf); code != 2 {
		t.Fatalf("unknown command expected exit 2, got %d", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"serve", "--slots", "s1:18101:198.51.100.11"}, &out, &errBuf); code != 2 {
		t.Fatalf("missing auth expected exit 2, got %d (stderr=%q)", code, errBuf.String())
	}
}
