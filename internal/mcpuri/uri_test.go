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

// These fixtures exercise netman v0.13.0's canonical escaping on concrete URIs.
func TestCanonicalConcreteNetmanParity(t *testing.T) {
	uri, err := Parse("DEMO+data://HOST/%66acturas/caf%c3%a9%25?view=%73hort", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := uri.Canonical(); got != "demo+data://host/facturas/caf%C3%A9%25?view=%73hort" {
		t.Fatalf("Canonical() = %q", got)
	}
}

func TestCanonicalTemplatePreservesVariables(t *testing.T) {
	for _, test := range []struct{ raw, want string }{
		{"DEMO+data://HOST/%66acturas/{id}?view=%73hort", "demo+data://host/facturas/{id}?view=%73hort"},
		{"DEMO+data://HOST/%66acturas/%7bid%7d?view=%73hort", "demo+data://host/facturas/%7Bid%7D?view=%73hort"},
	} {
		uri, err := Parse(test.raw, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := uri.Canonical(); got != test.want {
			t.Errorf("Canonical(%q) = %q, want %q", test.raw, got, test.want)
		}
	}
}
