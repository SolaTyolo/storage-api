package config

import (
	"os"
	"strings"
	"unicode"
)

// expandEnv replaces $VAR, ${VAR}, and ${VAR:-default} using the process environment.
// Unset variables expand to empty unless a default is given. $$ is a literal $.
func expandEnv(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '$' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 < len(s) && s[i+1] == '$' {
			b.WriteByte('$')
			i += 2
			continue
		}
		if i+1 < len(s) && s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				b.WriteByte(s[i])
				i++
				continue
			}
			inner := s[i+2 : i+2+end]
			name, def, hasDef := splitEnvDefault(inner)
			if v, ok := os.LookupEnv(name); ok {
				b.WriteString(v)
			} else if hasDef {
				b.WriteString(def)
			}
			i += 2 + end + 1
			continue
		}
		j := i + 1
		for j < len(s) && isEnvNameChar(rune(s[j]), j == i+1) {
			j++
		}
		if j == i+1 {
			b.WriteByte('$')
			i++
			continue
		}
		b.WriteString(os.Getenv(s[i+1 : j]))
		i = j
	}
	return b.String()
}

func splitEnvDefault(inner string) (name, def string, hasDef bool) {
	name, def, hasDef = strings.Cut(inner, ":-")
	return strings.TrimSpace(name), def, hasDef
}

func isEnvNameChar(r rune, first bool) bool {
	if first {
		return r == '_' || unicode.IsLetter(r)
	}
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
