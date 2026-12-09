package generate

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/gucodero/mcpman/internal/contract"
	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/module"
)

const manifestName = "mcpman.yaml"

var (
	envReference = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
	yamlLine     = regexp.MustCompile(`(?m)yaml: line ([0-9]+):`)
)

type Diagnostic struct {
	Code         string
	Line, Column int
	Message      string
}

func (d *Diagnostic) Error() string {
	return fmt.Sprintf("%s:%d:%d: mcpman: %s: %s", manifestName, d.Line, d.Column, d.Code, d.Message)
}

type project struct {
	prefix, path, module, version, pkg, endpoint string
	node                                         *yaml.Node
}

func diagnostic(code string, node *yaml.Node, format string, args ...any) *Diagnostic {
	d := &Diagnostic{Code: code, Line: 1, Column: 1, Message: fmt.Sprintf(format, args...)}
	if node != nil && node.Line > 0 {
		d.Line, d.Column = node.Line, node.Column
	}
	return d
}

func (p project) fail(code, operation, format string, args ...any) *Diagnostic {
	node := p.node
	for i := 0; i < len(p.node.Content); i += 2 {
		if p.node.Content[i].Value == operation {
			node = p.node.Content[i+1]
			break
		}
	}
	return diagnostic(code, node, "project %q, %s: %s", p.prefix, operation, fmt.Sprintf(format, args...))
}

func readManifest(dir string) ([]project, error) {
	file, err := os.Open(filepath.Join(dir, manifestName))
	if err != nil {
		return nil, diagnostic("MP001", nil, "cannot open manifest")
	}
	defer file.Close()
	return parseManifest(file)
}

func parseManifest(r io.Reader) ([]project, error) {
	dec := yaml.NewDecoder(r)
	var doc, extra yaml.Node
	if err := dec.Decode(&doc); err != nil {
		d := diagnostic("MP001", nil, "invalid YAML: %v", err)
		if match := yamlLine.FindStringSubmatch(err.Error()); match != nil {
			fmt.Sscan(match[1], &d.Line)
		}
		return nil, d
	}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, diagnostic("MP001", &extra, "expected exactly one YAML document")
	}
	fields, err := mapping(doc.Content[0], "manifest", "version", "projects")
	if err != nil {
		return nil, err
	}
	if v := fields["version"]; v == nil || v.Kind != yaml.ScalarNode || v.ShortTag() != "!!int" || v.Value != "1" {
		return nil, diagnostic("MP001", v, "version must be 1")
	}
	list := fields["projects"]
	if list == nil || list.Kind != yaml.SequenceNode || list.ShortTag() != "!!seq" || len(list.Content) == 0 {
		return nil, diagnostic("MP001", list, "projects must be a nonempty sequence")
	}
	projects := make([]project, 0, len(list.Content))
	seen := map[string]bool{}
	for i, node := range list.Content {
		p := project{node: node, pkg: "./cmd/mcp"}
		label := fmt.Sprintf("project %d", i+1)
		fields, err := mapping(node, label, "prefix", "path", "module", "package", "url")
		if err != nil {
			return nil, err
		}
		for j := 0; j < len(node.Content); j += 2 {
			key, value := node.Content[j].Value, node.Content[j+1]
			if value.Kind != yaml.ScalarNode || value.ShortTag() != "!!str" || strings.TrimSpace(value.Value) != value.Value || value.Value == "" {
				return nil, diagnostic("MP001", value, "%s, %s: expected a nonempty string", label, key)
			}
		}
		if field := fields["prefix"]; field != nil {
			p.prefix = field.Value
		}
		if !contract.ValidPrefix(p.prefix) || seen[p.prefix] {
			return nil, p.fail("MP001", "prefix", "invalid or duplicate prefix")
		}
		seen[p.prefix] = true
		if field := fields["path"]; field != nil {
			p.path = field.Value
			if !relativePath(p.path) {
				return nil, p.fail("MP001", "path", "expected a relative path")
			}
		}
		if field := fields["module"]; field != nil {
			var ok bool
			p.module, p.version, ok = strings.Cut(field.Value, "@")
			if !ok || module.Check(p.module, p.version) != nil || module.CanonicalVersion(p.version) != p.version {
				return nil, p.fail("MP001", "module", "expected a Go module with an exact version")
			}
		}
		if p.path == "" && p.module == "" {
			return nil, p.fail("MP001", "source", "expected path or module")
		}
		if field := fields["package"]; field != nil {
			dir := path.Clean(field.Value)
			if !relativePath(field.Value) || dir == ".." || strings.HasPrefix(dir, "../") ||
				strings.ContainsAny(field.Value, "@:*?[] \t\r\n") || strings.Contains(field.Value, "...") {
				return nil, p.fail("MP001", "package", "expected a package directory within the module")
			}
			p.pkg = "./" + dir
			if dir == "." {
				p.pkg = "."
			}
		}
		if field := fields["url"]; field == nil || !validEndpoint(field.Value) {
			return nil, p.fail("MP001", "url", "se requiere HTTPS, HTTP en loopback o una referencia a una variable de entorno")
		}
		p.endpoint = fields["url"].Value
		projects = append(projects, p)
	}
	return projects, nil
}

func mapping(node *yaml.Node, label string, keys ...string) (map[string]*yaml.Node, error) {
	if node.Kind != yaml.MappingNode || node.ShortTag() != "!!map" {
		return nil, diagnostic("MP001", node, "%s: expected a mapping", label)
	}
	fields := map[string]*yaml.Node{}
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		known := false
		for _, allowed := range keys {
			known = known || key.Value == allowed
		}
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || !known {
			return nil, diagnostic("MP001", key, "%s: unknown field %q", label, key.Value)
		}
		if fields[key.Value] != nil {
			return nil, diagnostic("MP001", key, "%s: duplicate field %q", label, key.Value)
		}
		fields[key.Value] = node.Content[i+1]
	}
	return fields, nil
}

func relativePath(s string) bool {
	return !path.IsAbs(s) && !strings.ContainsAny(s, "\\:\x00\r\n")
}

func validEndpoint(raw string) bool {
	if envReference.MatchString(raw) {
		return true
	}
	return validResolvedEndpoint(raw)
}

func validResolvedEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && (u.Scheme != "http" || !IsLoopback(u.Hostname()))) || u.Hostname() == "" || u.User != nil ||
		u.ForceQuery || strings.ContainsAny(raw, "?# \\\t\r\n{}") {
		return false
	}
	if !strings.HasPrefix(u.Host, "[") && strings.Count(u.Host, ":") > 1 {
		return false
	}
	if port := u.Port(); port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		return err == nil && value > 0
	}
	return !strings.HasSuffix(u.Host, ":")
}

// IsLoopback accepts numeric loopback addresses only.
func IsLoopback(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
}

// Endpoints resolves deployment URLs without inspecting the project sources.
func Endpoints(dir string) (map[string]string, error) {
	projects, err := readManifest(dir)
	if err != nil {
		return nil, err
	}
	endpoints := make(map[string]string, len(projects))
	for _, p := range projects {
		raw := p.endpoint
		if envReference.MatchString(raw) {
			raw = os.Getenv(raw[2 : len(raw)-1])
		}
		if !validResolvedEndpoint(raw) {
			return nil, p.fail("MP001", "url", "se requiere HTTPS o HTTP en una dirección loopback, con la variable de entorno resuelta")
		}
		endpoints[p.prefix] = raw
	}
	return endpoints, nil
}
