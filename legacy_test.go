package main

import (
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/ledger"
)

func TestLegacyCLIDispatch(t *testing.T) {
	// Non-legacy study state must NOT be intercepted by legacyCLI.
	studyDir := t.TempDir()
	ledgerDir := filepath.Join(studyDir, "ledger")
	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(ledgerDir, []ledger.Entry{{Kind: "study_registered", Data: []byte(`{"plan_id":"abc"}`)}}); err != nil {
		t.Fatal(err)
	}
	if code, handled := legacyCLI([]string{"--state", studyDir, "status"}, true); handled || code != 0 {
		t.Fatalf("expected study state not to be intercepted, got code=%d handled=%v", code, handled)
	}

	// Missing --state with --scenario returns exit 2.
	if code, handled := legacyCLI([]string{"--scenario", t.TempDir(), "plan"}, true); !handled || code != 2 {
		t.Fatalf("expected usage error exit 2 for missing --state, got code=%d handled=%v", code, handled)
	}

	// Unrelated command without --scenario or --state returns handled=false.
	if code, handled := legacyCLI([]string{"doctor"}, true); handled || code != 0 {
		t.Fatalf("expected doctor not to be intercepted, got code=%d handled=%v", code, handled)
	}
}
