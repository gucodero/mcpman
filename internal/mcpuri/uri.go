// Adapted from github.com/gucodero/netman v0.13.0 (MIT).
// Package mcpuri parses the restricted resource URI grammar used by structs.
package mcpuri

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

type URI struct {
	base  string
	query string
	parts []string
	vars  []string
}

var variable = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

func Parse(raw string, template bool) (URI, error) {
	bad := fmt.Errorf("invalid resource uri %q", raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || strings.ContainsAny(raw, "# \t\r\n") ||
		strings.ContainsAny(u.Host+u.RawQuery, "{}") {
		return URI{}, bad
	}
	if _, err := url.QueryUnescape(u.RawQuery); err != nil {
		return URI{}, bad
	}
	authority := url.URL{Scheme: u.Scheme, Host: strings.ToLower(u.Host)}
	result := URI{base: authority.String()}
	if u.RawQuery != "" || u.ForceQuery {
		result.query = "?" + u.RawQuery
	}
	if u.Path == "" {
		return result, nil
	}
	escaped := u.EscapedPath()
	// RawPath retains unescaped braces when there are template variables.
	if u.RawPath != "" {
		escaped = u.RawPath
	}
	if escaped == "/" {
		result.parts = []string{""}
		result.vars = []string{""}
		return result, nil
	}
	used := map[string]bool{}
	for _, segment := range strings.Split(strings.TrimPrefix(escaped, "/"), "/") {
		name := ""
		if template && strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			name = segment[1 : len(segment)-1]
			if !variable.MatchString(name) || used[name] {
				return URI{}, bad
			}
			used[name] = true
		} else if strings.ContainsAny(segment, "{}") {
			return URI{}, bad
		}
		value, err := url.PathUnescape(segment)
		if err != nil || value == "" || value == "." || value == ".." || strings.Contains(value, "/") || !utf8.ValidString(value) {
			return URI{}, bad
		}
		result.parts = append(result.parts, value)
		result.vars = append(result.vars, name)
	}
	return result, nil
}

func (u URI) Variables() []string {
	var variables []string
	for _, name := range u.vars {
		if name != "" {
			variables = append(variables, name)
		}
	}
	return variables
}

func (u URI) Overlaps(v URI) bool {
	if u.base != v.base || u.query != v.query || len(u.parts) != len(v.parts) {
		return false
	}
	for i, part := range u.parts {
		if part != v.parts[i] && (u.vars[i] == "" && v.vars[i] == "" || part == "" || v.parts[i] == "") {
			return false
		}
	}
	return true
}

// Canonical matches netman's escaping for concrete URIs. For templates it
// preserves {variable} so a variable and a literal %7Bvariable%7D stay distinct.
func (u URI) Canonical() string {
	var out strings.Builder
	out.WriteString(u.base)
	for i, part := range u.parts {
		out.WriteByte('/')
		if u.vars[i] != "" {
			out.WriteString(part)
		} else {
			out.WriteString(url.PathEscape(part))
		}
	}
	out.WriteString(u.query)
	return out.String()
}

func (u URI) Match(v URI) (map[string]string, bool) {
	if !u.Overlaps(v) {
		return nil, false
	}
	args := map[string]string{}
	for i, name := range u.vars {
		if name != "" {
			args[name] = v.parts[i]
		}
	}
	return args, true
}
