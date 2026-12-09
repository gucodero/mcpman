package generate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"strings"

	"github.com/gucodero/mcpman/internal/mcpuri"
)

type catalog struct {
	Version    int         `json:"version"`
	Module     string      `json:"module"`
	Package    string      `json:"package"`
	Mount      string      `json:"mount"`
	Operations []operation `json:"operations"`
}

type operation struct {
	Kind         string          `json:"kind"`
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	URI          string          `json:"uri"`
	MIME         string          `json:"mime"`
	InputSchema  map[string]any  `json:"inputSchema"`
	OutputSchema map[string]any  `json:"outputSchema"`
	Annotations  map[string]bool `json:"annotations"`
	Arguments    []argument      `json:"arguments"`
}

type argument struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// readCatalog validates the contract without re-encoding the inspector output.
func readCatalog(data []byte, modulePath, pkg, prefix string) (catalog, error) {
	var c catalog
	if !json.Valid(data) {
		return c, fmt.Errorf("invalid catalog JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := scanCatalogValue(dec, reflect.TypeFor[catalog]()); err != nil {
		return c, fmt.Errorf("invalid catalog JSON: %w", err)
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("invalid catalog JSON: %w", err)
	}
	if c.Version != 1 {
		return c, fmt.Errorf("unsupported catalog version %d", c.Version)
	}
	if c.Module != modulePath || c.Package != path.Join(modulePath, pkg) {
		return c, fmt.Errorf("catalog module or package does not match the source")
	}
	if !validMount(c.Mount) || c.Operations == nil {
		return c, fmt.Errorf("invalid catalog mount or missing operations array")
	}
	type key struct{ kind, value string }
	ids := map[key]bool{}
	names := map[key]bool{}
	var resources []mcpuri.URI
	for i, op := range c.Operations {
		bad := func(reason string) (catalog, error) {
			return c, fmt.Errorf("operation %d (%q): %s", i+1, op.ID, reason)
		}
		id := key{op.Kind, op.ID}
		if strings.TrimSpace(op.ID) == "" || ids[id] {
			return bad("missing or duplicate static ID")
		}
		ids[id] = true
		switch op.Kind {
		case "tool", "prompt":
			public := prefix + "__" + op.Name
			if !namePattern.MatchString(op.Name) || !namePattern.MatchString(public) || op.URI != "" || op.MIME != "" {
				return bad("invalid MCP name after prefixing or unexpected URI or MIME type")
			}
			if op.Kind == "tool" && op.InputSchema == nil {
				return bad("tool has no input schema")
			}
			name := key{op.Kind, public}
			if names[name] {
				return bad("duplicate prefixed MCP name")
			}
			names[name] = true
		case "resource", "resource_template":
			template := op.Kind == "resource_template"
			public, err := wrapURI(prefix, op.URI, template)
			if err != nil || op.Name != "" {
				return bad("invalid resource URI or unexpected name")
			}
			if media, params, err := mime.ParseMediaType(op.MIME); err != nil || len(params) != 0 ||
				!strings.Contains(media, "/") || strings.Contains(media, "*") {
				return bad("invalid resource MIME type")
			}
			uri, err := mcpuri.Parse(public, template)
			if err != nil || template != (len(uri.Variables()) != 0) {
				return bad("invalid prefixed resource URI or template")
			}
			for _, prior := range resources {
				if prior.Overlaps(uri) {
					return bad("overlapping prefixed resource URIs or templates")
				}
			}
			resources = append(resources, uri)
			if len(uri.Variables()) != len(op.Arguments) {
				return bad("resource arguments do not match URI variables")
			}
			for _, variable := range uri.Variables() {
				found := false
				for _, arg := range op.Arguments {
					found = found || arg.Name == variable && arg.Required
				}
				if !found {
					return bad("resource arguments do not match URI variables")
				}
			}
		default:
			return bad(fmt.Sprintf("unknown operation kind %q", op.Kind))
		}
		arguments := map[string]bool{}
		for _, arg := range op.Arguments {
			if arg.Name == "" || arguments[arg.Name] {
				return bad("missing or duplicate argument name")
			}
			arguments[arg.Name] = true
		}
	}
	return c, nil
}

func validMount(s string) bool {
	u, err := url.ParseRequestURI(s)
	return err == nil && s != "/" && path.Clean(s) == s && u.Path == s && u.Host == "" &&
		strings.HasPrefix(s, "/") && !strings.ContainsAny(s, "{}#? \t\r\n")
}

func wrapURI(prefix, raw string, template bool) (string, error) {
	if !prefixPattern.MatchString(prefix) {
		return "", fmt.Errorf("invalid URI prefix %q", prefix)
	}
	if _, err := mcpuri.Parse(raw, template); err != nil {
		return "", err
	}
	return "mcpman+" + prefix + "+" + raw, nil
}

// scanCatalogValue checks object members before typed decoding can discard duplicates.
func scanCatalogValue(dec *json.Decoder, expected reflect.Type) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name := key.(string)
			if seen[name] {
				return fmt.Errorf("duplicate JSON key %q", name)
			}
			seen[name] = true
			var fieldType reflect.Type
			if expected != nil && expected.Kind() == reflect.Struct {
				for field := range expected.Fields() {
					canonical := field.Tag.Get("json")
					if name == canonical {
						fieldType = field.Type
						break
					}
					if strings.EqualFold(name, canonical) {
						return fmt.Errorf("JSON key %q must be spelled %q", name, canonical)
					}
				}
			}
			if err := scanCatalogValue(dec, fieldType); err != nil {
				return err
			}
		}
	case json.Delim('['):
		var element reflect.Type
		if expected != nil && expected.Kind() == reflect.Slice {
			element = expected.Elem()
		}
		for dec.More() {
			if err := scanCatalogValue(dec, element); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = dec.Token()
	return err
}
