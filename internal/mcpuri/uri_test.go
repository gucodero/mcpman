package mcpuri

import "testing"

func TestHostCase(t *testing.T) {
	declared, err := Parse("ORDERS://Orders/{id}", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"ORDERS://Orders/X?key=Value", "orders://orders/X?key=Value"} {
		concrete, err := Parse(raw, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := concrete.Canonical(); got != "orders://orders/X?key=Value" {
			t.Errorf("Canonical(%q) = %q", raw, got)
		}
	}

	literal, err := Parse("orders://orders/X", false)
	if err != nil {
		t.Fatal(err)
	}
	if !declared.Overlaps(literal) || !literal.Overlaps(declared) {
		t.Error("expected mixed-case declaration to overlap the lowercase host")
	}
	if args, ok := declared.Match(literal); !ok || args["id"] != "X" {
		t.Errorf("Match = %v, %t", args, ok)
	}
}
