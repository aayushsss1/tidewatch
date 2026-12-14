package engine

import (
	"strings"
	"testing"
)

func TestSplitApproval(t *testing.T) {
	cases := []struct {
		name, in, incident, who string
		ok                      bool
	}{
		{"plain", inc1 + "@alice", inc1, "alice", true},
		{"no approver", "inc-1", inc1, defaultApprover, true},
		{"empty approver", inc1 + "@", inc1, defaultApprover, true},
		{"control chars stripped", inc1 + "@al\x1b[31mice\n\x00", inc1, "al[31mice", true},
		{"format chars stripped", "inc-1@al\u202eic\u200be", inc1, "alice", true},
		{"only control chars", inc1 + "@\n\t", inc1, defaultApprover, true},
		{"at the cap", "i@" + strings.Repeat("a", maxApproverLen), "i", strings.Repeat("a", maxApproverLen), true},
		{"over the cap", "i@" + strings.Repeat("a", maxApproverLen+1), "i", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inc, who, ok := splitApproval(c.in)
			if inc != c.incident || who != c.who || ok != c.ok {
				t.Fatalf("splitApproval(%q) = (%q, %q, %v), want (%q, %q, %v)", c.in, inc, who, ok, c.incident, c.who, c.ok)
			}
		})
	}
}
