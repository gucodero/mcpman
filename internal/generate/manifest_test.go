package generate

import (
	"errors"
	"strings"
	"testing"
)

const localManifest = `version: 1
projects:
  - prefix: pedidos
    path: ../pedidos
    url: ${PEDIDOS_MCP_URL}
`

func TestManifest(t *testing.T) {
	valid := localManifest + `  - prefix: almacen-2
    module: example.com/almacen/v2@v2.0.0-20260102030405-abcdef012345
    package: herramientas/mcp
    url: https://example.com/api/mcp
`
	projects, err := parseManifest(strings.NewReader(valid))
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 2 || projects[0].pkg != "./cmd/mcp" || projects[1].pkg != "./herramientas/mcp" {
		t.Fatalf("projects = %+v", projects)
	}
	for name, data := range map[string]string{
		"version":            strings.Replace(localManifest, "version: 1", "version: 2", 1),
		"quoted version":     strings.Replace(localManifest, "version: 1", "version: '1'", 1),
		"unknown field":      localManifest + "    extra: true\n",
		"duplicate key":      localManifest + "    path: ../otro\n",
		"duplicate prefix":   localManifest + "  - prefix: pedidos\n    path: .\n    url: https://example.com\n",
		"bad prefix":         strings.Replace(localManifest, "prefix: pedidos", "prefix: Pedidos", 1),
		"empty projects":     "version: 1\nprojects: []\n",
		"empty document":     "---\n",
		"trailing document":  localManifest + "---\nversion: 1\n",
		"alias":              "version: 1\nprojects: &p [*p]\n",
		"escape":             localManifest + "    package: ./cmd/../../..\n",
		"absolute source":    strings.Replace(localManifest, "../pedidos", "/pedidos", 1),
		"missing source":     strings.Replace(localManifest, "    path: ../pedidos\n", "", 1),
		"nonexact version":   localManifest + "    module: example.com/app@latest\n",
		"major mismatch":     localManifest + "    module: example.com/app/v2@v1.2.3\n",
		"credential":         strings.Replace(localManifest, "${PEDIDOS_MCP_URL}", "https://user:pass@example.com/mcp", 1),
		"empty query":        strings.Replace(localManifest, "${PEDIDOS_MCP_URL}", "https://example.com/mcp?", 1),
		"empty fragment":     strings.Replace(localManifest, "${PEDIDOS_MCP_URL}", "https://example.com/mcp#", 1),
		"multiple variables": strings.Replace(localManifest, "${PEDIDOS_MCP_URL}", "${A}${B}", 1),
		"http":               strings.Replace(localManifest, "${PEDIDOS_MCP_URL}", "http://localhost/mcp", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseManifest(strings.NewReader(data))
			var d *Diagnostic
			if !errors.As(err, &d) || d.Code != "MP001" || d.Line < 1 || d.Column < 1 {
				t.Fatalf("expected a positioned MP001, got %v", err)
			}
		})
	}
	_, err = parseManifest(strings.NewReader(localManifest + "    path: ../otro\n"))
	if err == nil || !strings.HasPrefix(err.Error(), "mcpman.yaml:6:5: mcpman: MP001:") {
		t.Fatalf("duplicate key position: %v", err)
	}
}

func TestEndpointPortBoundaries(t *testing.T) {
	for _, endpoint := range []string{"https://example.com:1/mcp", "https://example.com:65535/mcp", "https://[::1]:65535/mcp", "https://[2001:db8::1]:443/mcp", "https://[::1]/mcp"} {
		if _, err := parseManifest(strings.NewReader(strings.Replace(localManifest, "${PEDIDOS_MCP_URL}", endpoint, 1))); err != nil {
			t.Errorf("%s: %v", endpoint, err)
		}
	}
}
