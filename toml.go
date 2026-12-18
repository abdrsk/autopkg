package main

// A deliberately small TOML-subset parser (stdlib only, so the whole tool
// builds offline into one static binary). Supported: comments, [tables],
// [dotted.tables], strings ("..." and '...'), integers, booleans and
// (multi-line) arrays of those. Not supported: inline tables, arrays of
// tables, dates, floats, multi-line strings. Unsupported syntax is rejected
// with a line number rather than silently misread.

import (
	"fmt"
	"strconv"
	"strings"
)

func parseTOML(src string) (map[string]any, error) {
	root := map[string]any{}
	cur := root
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(stripComment(lines[i]))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && !strings.Contains(line, "=") {
			if strings.HasPrefix(line, "[[") || !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("line %d: unsupported table header %q", i+1, line)
			}
			cur = root
			for _, part := range strings.Split(line[1:len(line)-1], ".") {
				part = strings.TrimSpace(part)
				if part == "" {
					return nil, fmt.Errorf("line %d: empty table name", i+1)
				}
				next, ok := cur[part]
				if !ok {
					m := map[string]any{}
					cur[part] = m
					cur = m
					continue
				}
				m, ok := next.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("line %d: %q is already a value", i+1, part)
				}
				cur = m
			}
			continue
		}
		eq := strings.Index(line, "=")
		if eq < 1 {
			return nil, fmt.Errorf("line %d: expected key = value", i+1)
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if strings.ContainsAny(key, " \t\"'.") {
			return nil, fmt.Errorf("line %d: unsupported key %q", i+1, key)
		}
		for strings.HasPrefix(val, "[") && !bracketsBalanced(val) {
			i++
			if i >= len(lines) {
				return nil, fmt.Errorf("line %d: unterminated array", i)
			}
			val += " " + strings.TrimSpace(stripComment(lines[i]))
		}
		v, err := parseValue(val)
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", i+1, err)
		}
		if _, dup := cur[key]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", i+1, key)
		}
		cur[key] = v
	}
	return root, nil
}

// scan walks s calling fn for every byte outside a string literal.
func scan(s string, fn func(i int, c byte) bool) {
	var q byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if q != 0 {
			if c == '\\' && q == '"' {
				i++
			} else if c == q {
				q = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			q = c
			continue
		}
		if !fn(i, c) {
			return
		}
	}
}

func stripComment(s string) string {
	cut := len(s)
	scan(s, func(i int, c byte) bool {
		if c == '#' {
			cut = i
			return false
		}
		return true
	})
	return s[:cut]
}

func bracketsBalanced(s string) bool {
	depth := 0
	scan(s, func(_ int, c byte) bool {
		switch c {
		case '[':
			depth++
		case ']':
			depth--
		}
		return true
	})
	return depth <= 0
}

func parseValue(s string) (any, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return nil, fmt.Errorf("missing value")
	case s[0] == '"':
		u, err := strconv.Unquote(s)
		if err != nil {
			return nil, fmt.Errorf("bad string %s", s)
		}
		return u, nil
	case s[0] == '\'':
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return nil, fmt.Errorf("bad string %s", s)
		}
		return s[1 : len(s)-1], nil
	case s == "true":
		return true, nil
	case s == "false":
		return false, nil
	case s[0] == '[':
		if s[len(s)-1] != ']' {
			return nil, fmt.Errorf("bad array %s", s)
		}
		inner := s[1 : len(s)-1]
		var parts []string
		start := 0
		depth := 0
		scan(inner, func(i int, c byte) bool {
			switch c {
			case '[':
				depth++
			case ']':
				depth--
			case ',':
				if depth == 0 {
					parts = append(parts, inner[start:i])
					start = i + 1
				}
			}
			return true
		})
		parts = append(parts, inner[start:])
		out := []any{}
		for _, p := range parts {
			if strings.TrimSpace(p) == "" {
				continue // tolerates a trailing comma
			}
			v, err := parseValue(p)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("unsupported value %q", s)
	}
	return n, nil
}
