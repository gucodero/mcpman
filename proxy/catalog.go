package proxy

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"

	"github.com/gucodero/mcpman/internal/contract"
	"github.com/gucodero/mcpman/internal/mcpuri"
	"github.com/gucodero/mcpman/internal/pinned"
)

// Project contains the fixed routing descriptors for an upstream.
type Project struct {
	Prefix     string
	Operations []Operation
}

// Operation identifies a declared MCP operation.
type Operation struct {
	Kind, ID, Name, URI string
}

type resourceRoute struct {
	raw string
	uri mcpuri.URI
}

type routing struct {
	transport   http.RoundTripper
	slots       chan struct{}
	streamSlots chan struct{}
	Project
	endpoint             string
	names                map[string]map[string]bool
	resources, templates []resourceRoute
}

func (p *routing) resource(raw string) (string, bool) {
	concrete, err := mcpuri.Parse(raw, false)
	if err != nil {
		return "", false
	}
	for _, exact := range p.resources {
		if _, ok := exact.uri.Match(concrete); ok {
			return exact.raw, true
		}
	}
	matches := 0
	for _, template := range p.templates {
		if _, ok := template.uri.Match(concrete); ok {
			matches++
		}
	}
	if matches == 1 {
		return raw, true
	}
	return "", false
}

func (p *routing) rewrite(raw string) string {
	if _, ok := p.resource(raw); ok {
		return contract.PublicURI(p.Prefix, raw)
	}
	return raw
}

func (p *routing) listedURI(raw string, template bool) bool {
	candidate, err := mcpuri.Parse(raw, template)
	if err != nil {
		return false
	}
	if !template {
		for _, route := range p.resources {
			if _, ok := route.uri.Match(candidate); ok {
				return true
			}
		}
		return false
	}
	for _, route := range p.templates {
		if route.uri.Canonical() == candidate.Canonical() {
			return true
		}
	}
	return false
}

func index(project Project, endpoint string) (*routing, error) {
	if !contract.ValidPrefix(project.Prefix) {
		return nil, fmt.Errorf("MP005: prefijo generado inválido %q", project.Prefix)
	}
	p := &routing{Project: project, endpoint: endpoint, names: map[string]map[string]bool{"tool": {}, "prompt": {}}}
	for _, op := range project.Operations {
		switch op.Kind {
		case "tool", "prompt":
			if !contract.ValidName(p.Prefix, op.Name) || p.names[op.Kind][op.Name] {
				return nil, fmt.Errorf("MP005: nombre generado inválido en %q", p.Prefix)
			}
			p.names[op.Kind][op.Name] = true
		case "resource", "resource_template":
			template := op.Kind == "resource_template"
			uri, err := mcpuri.Parse(op.URI, template)
			if err != nil || template != (len(uri.Variables()) != 0) {
				return nil, fmt.Errorf("MP005: URI generada inválida en %q", p.Prefix)
			}
			for _, existing := range [][]resourceRoute{p.resources, p.templates} {
				for _, route := range existing {
					if route.uri.Overlaps(uri) {
						return nil, fmt.Errorf("MP005: rutas generadas ambiguas en %q", p.Prefix)
					}
				}
			}
			route := resourceRoute{raw: op.URI, uri: uri}
			if template {
				p.templates = append(p.templates, route)
			} else {
				p.resources = append(p.resources, route)
			}
		default:
			return nil, fmt.Errorf("MP005: clase generada inválida en %q", p.Prefix)
		}
	}
	return p, nil
}

func verify(files fs.FS, projects []Project) error {
	lock, catalogs, err := pinned.Verify(files)
	if err != nil {
		return err
	}
	if len(lock.Projects) != len(projects) {
		return fmt.Errorf("MP005: los proyectos de las tablas difieren del lock")
	}
	for i, p := range projects {
		if lock.Projects[i].Prefix != p.Prefix {
			return fmt.Errorf("MP005: prefijos incoherentes en las tablas y el lock")
		}
		raw := catalogs[p.Prefix]
		var c struct {
			Version    int
			Operations []Operation
		}
		if json.Unmarshal(raw, &c) != nil || c.Version != 1 || len(c.Operations) != len(p.Operations) {
			return fmt.Errorf("MP005: tablas incoherentes con el catálogo de %q", p.Prefix)
		}
		fixed := make(map[Operation]bool, len(c.Operations))
		for _, op := range c.Operations {
			fixed[op] = true
		}
		for _, op := range p.Operations {
			if !fixed[op] {
				return fmt.Errorf("MP005: operación incoherente en el catálogo de %q", p.Prefix)
			}
			delete(fixed, op)
		}
	}
	return nil
}
