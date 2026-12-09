package contract

import (
	"regexp"
	"strings"
)

var prefixPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
var namePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

const nameSeparator = "__"
const uriNamespace = "mcpman+"

func ValidPrefix(prefix string) bool { return prefixPattern.MatchString(prefix) }

func ValidName(prefix, name string) bool {
	return ValidPrefix(prefix) && name != "" && namePattern.MatchString(PublicName(prefix, name))
}

func PublicName(prefix, name string) string { return prefix + nameSeparator + name }

func SplitName(name string) (string, string, bool) {
	prefix, original, ok := strings.Cut(name, nameSeparator)
	return prefix, original, ok && ValidName(prefix, original)
}

func PublicURI(prefix, raw string) string { return uriNamespace + prefix + "+" + raw }

func SplitURI(raw string) (string, string, bool) {
	value, wrapped := strings.CutPrefix(raw, uriNamespace)
	prefix, original, ok := strings.Cut(value, "+")
	return prefix, original, wrapped && ok && original != "" && ValidPrefix(prefix)
}
