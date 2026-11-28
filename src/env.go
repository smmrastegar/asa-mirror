package main

import (
	"net/url"
	"regexp"
	"strings"
)

var envLine = regexp.MustCompile(`^(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$`)

type kv struct{ K, V string }

// parseDotenv is the factory's envfmt.js in Go: one pair of matching quotes stripped,
// \n \t \" \\ expanded inside double quotes (in one pass), trailing " # comment"
// dropped on unquoted values. Order and duplicates are kept: docker uses the last.
func parseDotenv(s string) []kv {
	var out []kv
	for _, raw := range regexp.MustCompile(`\r?\n`).Split(s, -1) {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := envLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		v := m[2]
		switch {
		case strings.HasPrefix(v, `"`):
			end := strings.LastIndex(v, `"`)
			if end > 0 {
				v = v[1:end]
			} else {
				v = v[1:]
			}
			var b strings.Builder
			for i := 0; i < len(v); i++ {
				if v[i] == '\\' && i+1 < len(v) {
					switch v[i+1] {
					case 'n':
						b.WriteByte('\n')
						i++
						continue
					case 't':
						b.WriteByte('\t')
						i++
						continue
					case '"', '\\':
						b.WriteByte(v[i+1])
						i++
						continue
					}
				}
				b.WriteByte(v[i])
			}
			v = b.String()
		case strings.HasPrefix(v, "'"):
			end := strings.LastIndex(v, "'")
			if end > 0 {
				v = v[1:end]
			} else {
				v = v[1:]
			}
		default:
			v = strings.TrimSpace(regexp.MustCompile(`\s+#.*$`).ReplaceAllString(v, ""))
		}
		out = append(out, kv{m[1], v})
	}
	return out
}

// parseConf reads site.conf (bash KEY=VALUE); last value wins like in bash.
func parseConf(s string) map[string]string {
	c := map[string]string{}
	for _, e := range parseDotenv(s) {
		c[e.K] = e.V
	}
	return c
}

// rewriteDBURL points a factory connection string (127.0.0.1/localhost on 5433
// or PgBouncer 6432) at the mirror's Postgres, keeping the query string
// (schema, connection_limit, ...). Other values come back unchanged.
func rewriteDBURL(v, user, pass, db string) (string, bool) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return v, false
	}
	h := u.Hostname()
	if h != "127.0.0.1" && h != "localhost" {
		return v, false
	}
	u.User = url.UserPassword(user, pass)
	u.Host = "asam-pg:5432"
	u.Path = "/" + db
	q := u.Query()
	q.Del("pgbouncer") // straight to Postgres now
	u.RawQuery = q.Encode()
	return u.String(), true
}
