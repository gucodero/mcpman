package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gucodero/mcpman/internal/contract"
	"github.com/gucodero/mcpman/internal/mcpuri"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fixedURI = "demo+data://HOST/fixed"
const templateURI = "demo+data://HOST/items/{id}?view=short"
const concreteURI = "demo+data://HOST/items/caf%C3%A9%25?view=short"

func project(prefix string) Project {
	return Project{Prefix: prefix, Operations: []Operation{
		{Kind: "tool", ID: "tool", Name: "echo"},
		{Kind: "prompt", ID: "prompt", Name: "echo"},
		{Kind: "resource", ID: "resource", URI: fixedURI},
		{Kind: "resource_template", ID: "template", URI: templateURI},
	}}
}

func TestRouting(t *testing.T) {
	for _, test := range []struct{ public, name string }{
		{"alpha__echo", "echo"},
		{"alpha__echo__extra", "echo__extra"},
	} {
		prefix, original, ok := contract.SplitName(test.public)
		if !ok || prefix != "alpha" || original != test.name || contract.PublicName("alpha", test.name) != test.public {
			t.Fatalf("nombre: %q %q %v", prefix, original, ok)
		}
	}
	for _, test := range []struct{ public, raw string }{
		{"mcpman+alpha+demo+data://HOST/fixed", fixedURI},
		{"mcpman+alpha+demo+data://HOST/items/{id}?view=short", templateURI},
		{"mcpman+alpha+demo+data://HOST/items/caf%C3%A9%25?view=short", concreteURI},
	} {
		prefix, original, ok := contract.SplitURI(test.public)
		if !ok || prefix != "alpha" || original != test.raw || contract.PublicURI("alpha", test.raw) != test.public {
			t.Fatalf("URI: %q %q %v", prefix, original, ok)
		}
	}
	p, err := index(project("alpha"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ input, want string }{
		{"demo+data://host/%66ixed", fixedURI},
		{concreteURI, concreteURI},
		{strings.Replace(concreteURI, "short", "full", 1), ""},
		{"https://example.com/fixed", ""},
		{"demo+data://host/items/a%2Fb?view=short", ""},
	} {
		got, ok := p.resource(test.input)
		if got != test.want || ok != (test.want != "") {
			t.Errorf("resource(%q) = %q, %v", test.input, got, ok)
		}
	}
	if !p.listedURI("demo+data://host/%69tems/{id}?view=short", true) {
		t.Fatal("plantilla canónica excluida")
	}
	ambiguous, err := mcpuri.Parse(strings.Replace(templateURI, "{id}", "{name}", 1), true)
	if err != nil {
		t.Fatal(err)
	}
	p.templates = append(p.templates, resourceRoute{uri: ambiguous})
	if _, ok := p.resource(concreteURI); ok {
		t.Fatal("plantilla ambigua resuelta")
	}
}

func TestRewriteContents(t *testing.T) {
	p, err := index(project("alpha"), "")
	if err != nil {
		t.Fatal(err)
	}
	resource := &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: concreteURI, MIMEType: "text/plain", Text: "contenido"}}
	link := &mcp.ResourceLink{URI: fixedURI}
	external := &mcp.ResourceLink{URI: "https://example.com/fixed"}
	text := &mcp.TextContent{Text: fixedURI}
	for _, item := range []mcp.Content{resource, link, external, text} {
		p.rewriteContent(item)
	}
	if resource.Resource.URI != "mcpman+alpha+demo+data://HOST/items/caf%C3%A9%25?view=short" || link.URI != "mcpman+alpha+demo+data://HOST/fixed" ||
		external.URI != "https://example.com/fixed" || text.Text != fixedURI || resource.Resource.MIMEType != "text/plain" {
		t.Fatalf("reescritura incorrecta: %+v %+v %+v %+v", resource.Resource, link, external, text)
	}
}

func TestVerifyEmbeddedFiles(t *testing.T) {
	p := project("alpha")
	catalog, err := json.Marshal(struct {
		Version    int
		Operations []Operation
	}{1, p.Operations})
	if err != nil {
		t.Fatal(err)
	}
	tables := []byte("generated tables")
	hash := func(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
	lock := fmt.Sprintf(`{"version":1,"generatedSHA256":%q,"projects":[{"prefix":"alpha","sha256":%q}]}`, hash(tables), hash(catalog))
	files := fstest.MapFS{
		"cmd/mcp/catalogo_gen.go": {Data: tables},
		"catalogos/alpha.json":    {Data: catalog},
		"mcpman.lock.json":        {Data: []byte(lock)},
	}
	if err := verify(files, []Project{p}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cmd/mcp/catalogo_gen.go", "catalogos/alpha.json"} {
		original := files[name]
		files[name] = &fstest.MapFile{Data: []byte("changed")}
		if err := verify(files, []Project{p}); err == nil || !strings.Contains(err.Error(), "MP005") {
			t.Fatalf("cambio en %s: %v", name, err)
		}
		files[name] = original
	}
}
