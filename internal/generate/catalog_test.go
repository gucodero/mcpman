package generate

import (
	"strings"
	"testing"

	"github.com/gucodero/mcpman/internal/mcpuri"
)

const testCatalog = `{
  "version":1, "module":"example.com/app", "package":"example.com/app/cmd/mcp", "mount":"/mcp",
  "newEnvelope":[1,2],
  "operations":[
    {"kind":"tool","id":"APIRead","name":"read","inputSchema":{"type":"object"},"newOperation":true},
    {"kind":"prompt","id":"read","name":"read"},
    {"kind":"resource","id":"literal","uri":"test://EXAMPLE/other","mime":"text/plain"},
    {"kind":"resource_template","id":"template","uri":"test://example/items/{id}","mime":"text/plain",
      "arguments":[{"name":"id","required":true}]}
  ]
}`

func TestCatalog(t *testing.T) {
	if got, err := readCatalog([]byte(testCatalog), "example.com/app", "./cmd/mcp", "uno"); err != nil || len(got.Operations) != 4 {
		t.Fatalf("catalog = %+v, %v", got, err)
	}
	for name, data := range map[string]string{
		"v2":                 strings.Replace(testCatalog, `"version":1`, `"version":2`, 1),
		"kind":               strings.Replace(testCatalog, `"kind":"prompt"`, `"kind":"extension"`, 1),
		"origin":             strings.Replace(testCatalog, `"example.com/app/cmd/mcp"`, `"example.com/app/cmd/server"`, 1),
		"mount":              strings.Replace(testCatalog, `"/mcp"`, `"https://example.com/mcp"`, 1),
		"missing operations": strings.Replace(testCatalog, `"operations"`, `"other"`, 1),
		"duplicate name":     strings.Replace(testCatalog, `"kind":"prompt"`, `"kind":"tool","inputSchema":{}`, 1),
		"duplicate ID":       strings.Replace(testCatalog, `"kind":"prompt","id":"read","name":"read"`, `"kind":"tool","id":"APIRead","name":"other","inputSchema":{}`, 1),
		"overlap":            strings.Replace(testCatalog, "test://EXAMPLE/other", "test://EXAMPLE/items/%31", 1),
		"too long":           strings.Replace(testCatalog, `"name":"read"`, `"name":"`+strings.Repeat("a", 126)+`"`, 1),
		"missing arg":        strings.Replace(testCatalog, `"name":"id"`, `"name":"other"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := readCatalog([]byte(data), "example.com/app", "./cmd/mcp", "uno"); err == nil {
				t.Fatal("accepted invalid catalog")
			}
		})
	}
}

func TestWrappedURI(t *testing.T) {
	raw := "a+b://EXAMPLE/%66acturas/{id}?vista=%63orta"
	got, err := wrapURI("pedidos", raw, true)
	if err != nil || got != "mcpman+pedidos+a+b://EXAMPLE/%66acturas/{id}?vista=%63orta" {
		t.Fatalf("wrapURI = %q, %v", got, err)
	}
	template, err := mcpuri.Parse(got, true)
	if err != nil {
		t.Fatal(err)
	}
	concrete, err := mcpuri.Parse("mcpman+pedidos+a+b://example/facturas/caf%C3%A9?vista=%63orta", false)
	if err != nil {
		t.Fatal(err)
	}
	if args, ok := template.Match(concrete); !ok || args["id"] != "café" {
		t.Fatalf("match = %v, %v", args, ok)
	}
	if got := concrete.Canonical(); got != "mcpman+pedidos+a+b://example/facturas/caf%C3%A9?vista=%63orta" {
		t.Fatalf("canonical = %q", got)
	}
	unrelated, err := mcpuri.Parse("mcpman+otro+a+b://example/facturas/caf%C3%A9?vista=%63orta", false)
	if err != nil || template.Overlaps(unrelated) {
		t.Fatal("different project schemes overlap")
	}
	for _, raw := range []string{"a:opaque", "a://u@host/path", "a://host/%2F", "a://host/x/{id}/{id}", "a://host/x?q={id}", "a://host/x#"} {
		if _, err := wrapURI("pedidos", raw, true); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestDuplicateCatalogKeys(t *testing.T) {
	for _, pair := range [][2]string{
		{`"version":1`, `"version":2,"ver\u0073ion":1`},
		{`"kind":"tool"`, `"kind":"prompt","kind":"tool"`},
		{`"type":"object"`, `"type":"string","type":"object"`},
		{`"newEnvelope":[1,2]`, `"newEnvelope":[{"extra":1,"extra":2}]`},
	} {
		data := strings.Replace(testCatalog, pair[0], pair[1], 1)
		if _, err := readCatalog([]byte(data), "example.com/app", "./cmd/mcp", "uno"); err == nil || !strings.Contains(err.Error(), "duplicate JSON key") {
			t.Errorf("expected duplicate key rejection for %s, got %v", pair[1], err)
		}
	}
}

func TestCatalogFieldSpelling(t *testing.T) {
	for _, pair := range [][2]string{
		{`"version":1`, `"Version":1`},
		{`"operations":`, `"OPERATIONS":`},
		{`"kind":"tool"`, `"Kind":"tool","kind":"tool"`},
		{`"inputSchema":`, `"inputschema":`},
		{`"required":true`, `"Required":true`},
	} {
		data := strings.Replace(testCatalog, pair[0], pair[1], 1)
		if _, err := readCatalog([]byte(data), "example.com/app", "./cmd/mcp", "uno"); err == nil || !strings.Contains(err.Error(), "must be spelled") {
			t.Errorf("expected canonical key rejection for %s, got %v", pair[1], err)
		}
	}

	data := strings.Replace(testCatalog, `"type":"object"`, `"type":"object","Type":"custom","Version":1,"Required":true`, 1)
	data = strings.Replace(data, `"required":true`, `"required":true,"NewArgument":{"Name":"custom"}`, 1)
	c, err := readCatalog([]byte(data), "example.com/app", "./cmd/mcp", "uno")
	if err != nil {
		t.Fatal(err)
	}
	schema := c.Operations[0].InputSchema
	if schema["type"] != "object" || schema["Type"] != "custom" || schema["Required"] != true {
		t.Fatalf("schema keys changed: %v", schema)
	}
}
