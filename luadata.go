package main

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// A literal-only reader for WoW SavedVariables files ("Name = { ... }" statements). It never runs
// anything: only strings, numbers, booleans, nil and nested tables are understood, and anything
// else (identifiers as values, function calls, operators, long strings, `local`) is an error.
// The file is read-only input; nothing here writes back to it.

const (
	luaMaxFileBytes   = 20 << 20 // SavedVariables beyond this are refused outright
	luaMaxDepth       = 24       // the guild export nests 4 deep; WoW's own files rarely pass 10
	luaMaxValues      = 2_000_000
	luaMaxStringBytes = 1 << 20
)

// luaTable is a parsed table. Positional entries and `[n] =` entries both land in Idx; string keys
// (`name =` and `["name"] =`) land in Str. nil values are dropped, as in Lua.
type luaTable struct {
	Str map[string]any
	Idx map[int]any
}

func newLuaTable() *luaTable {
	return &luaTable{Str: map[string]any{}, Idx: map[int]any{}}
}

// Seq returns the values at 1..n for the longest run with no gap.
func (t *luaTable) Seq() []any {
	if t == nil {
		return nil
	}
	var out []any
	for i := 1; ; i++ {
		v, ok := t.Idx[i]
		if !ok {
			return out
		}
		out = append(out, v)
	}
}

type luaParser struct {
	data   []byte
	pos    int
	values int
}

// parseLuaVariables reads every top-level "Name = value" statement.
func parseLuaVariables(data []byte) (map[string]any, error) {
	if len(data) > luaMaxFileBytes {
		return nil, fmt.Errorf("file is larger than %d MiB", luaMaxFileBytes>>20)
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	p := &luaParser{data: data}
	vars := map[string]any{}
	for {
		if err := p.skipSpace(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.data) {
			return vars, nil
		}
		name, ok := p.ident()
		if !ok {
			return nil, p.errf("expected a variable name")
		}
		if err := p.skipSpace(); err != nil {
			return nil, err
		}
		if !p.consume('=') || p.peekIs('=') {
			return nil, p.errf("expected '=' after %q (only plain assignments are allowed)", name)
		}
		value, err := p.value(0)
		if err != nil {
			return nil, err
		}
		vars[name] = value
		if err := p.skipSpace(); err != nil {
			return nil, err
		}
		p.consume(';')
	}
}

func (p *luaParser) errf(format string, args ...any) error {
	line := 1 + bytes.Count(p.data[:min(p.pos, len(p.data))], []byte{'\n'})
	return fmt.Errorf("lua parse error at line %d: %s", line, fmt.Sprintf(format, args...))
}

func (p *luaParser) peekIs(c byte) bool { return p.pos < len(p.data) && p.data[p.pos] == c }

func (p *luaParser) consume(c byte) bool {
	if p.peekIs(c) {
		p.pos++
		return true
	}
	return false
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentChar(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') }

func (p *luaParser) ident() (string, bool) {
	if p.pos >= len(p.data) || !isIdentStart(p.data[p.pos]) {
		return "", false
	}
	start := p.pos
	for p.pos < len(p.data) && isIdentChar(p.data[p.pos]) {
		p.pos++
	}
	return string(p.data[start:p.pos]), true
}

// longBracketLevel returns the level of a "[==[" opener at pos, or -1.
func (p *luaParser) longBracketLevel(at int) int {
	if at >= len(p.data) || p.data[at] != '[' {
		return -1
	}
	i := at + 1
	for i < len(p.data) && p.data[i] == '=' {
		i++
	}
	if i < len(p.data) && p.data[i] == '[' {
		return i - at - 1
	}
	return -1
}

// skipSpace skips whitespace and comments (line and long). Comments are ignored, never evaluated.
func (p *luaParser) skipSpace() error {
	for p.pos < len(p.data) {
		c := p.data[p.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			p.pos++
		case c == '-' && p.pos+1 < len(p.data) && p.data[p.pos+1] == '-':
			p.pos += 2
			if level := p.longBracketLevel(p.pos); level >= 0 {
				closer := "]" + strings.Repeat("=", level) + "]"
				end := bytes.Index(p.data[p.pos:], []byte(closer))
				if end < 0 {
					return p.errf("unterminated block comment")
				}
				p.pos += end + len(closer)
				continue
			}
			for p.pos < len(p.data) && p.data[p.pos] != '\n' {
				p.pos++
			}
		default:
			return nil
		}
	}
	return nil
}

func (p *luaParser) value(depth int) (any, error) {
	if err := p.skipSpace(); err != nil {
		return nil, err
	}
	if p.pos >= len(p.data) {
		return nil, p.errf("unexpected end of file")
	}
	p.values++
	if p.values > luaMaxValues {
		return nil, p.errf("too many values")
	}
	c := p.data[p.pos]
	switch {
	case c == '{':
		return p.table(depth + 1)
	case c == '"' || c == '\'':
		return p.str()
	case c == '[':
		return nil, p.errf("long strings are not allowed")
	case c == '-' || c == '.' || (c >= '0' && c <= '9'):
		return p.number()
	case isIdentStart(c):
		word, _ := p.ident()
		switch word {
		case "true":
			return true, nil
		case "false":
			return false, nil
		case "nil":
			return nil, nil
		}
		return nil, p.errf("%q is not a literal value", word)
	}
	return nil, p.errf("unexpected character %q", c)
}

func (p *luaParser) number() (any, error) {
	start := p.pos
	if p.peekIs('-') {
		p.pos++
	}
	digitsFrom := p.pos
	if p.pos+1 < len(p.data) && p.data[p.pos] == '0' && (p.data[p.pos+1] == 'x' || p.data[p.pos+1] == 'X') {
		p.pos += 2
		for p.pos < len(p.data) && isHexDigit(p.data[p.pos]) {
			p.pos++
		}
		text := string(p.data[digitsFrom+2 : p.pos])
		if text == "" {
			return nil, p.errf("malformed number")
		}
		n, err := strconv.ParseUint(text, 16, 64)
		if err != nil {
			return nil, p.errf("malformed number")
		}
		f := float64(n)
		if p.data[start] == '-' {
			f = -f
		}
		return f, p.numberEnd()
	}
	for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
		p.pos++
	}
	if p.peekIs('.') {
		p.pos++
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.data) && (p.data[p.pos] == '+' || p.data[p.pos] == '-') {
			p.pos++
		}
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}
	f, err := strconv.ParseFloat(string(p.data[start:p.pos]), 64)
	var numErr *strconv.NumError
	if err != nil && !(errors.As(err, &numErr) && numErr.Err == strconv.ErrRange) {
		return nil, p.errf("malformed number")
	}
	return f, p.numberEnd()
}

func (p *luaParser) numberEnd() error {
	if p.pos < len(p.data) && (isIdentChar(p.data[p.pos]) || p.data[p.pos] == '.') {
		return p.errf("malformed number")
	}
	return nil
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func (p *luaParser) str() (any, error) {
	quote := p.data[p.pos]
	p.pos++
	var out []byte
	for {
		if p.pos >= len(p.data) {
			return nil, p.errf("unterminated string")
		}
		if len(out) > luaMaxStringBytes {
			return nil, p.errf("string is too long")
		}
		c := p.data[p.pos]
		p.pos++
		switch {
		case c == quote:
			return string(out), nil
		case c == '\n' || c == '\r':
			return nil, p.errf("unterminated string")
		case c != '\\':
			out = append(out, c)
			continue
		}
		if p.pos >= len(p.data) {
			return nil, p.errf("unterminated string")
		}
		e := p.data[p.pos]
		p.pos++
		switch e {
		case 'a':
			out = append(out, 7)
		case 'b':
			out = append(out, 8)
		case 'f':
			out = append(out, 12)
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, 11)
		case '\n':
			out = append(out, '\n')
		case 'x':
			if p.pos+2 > len(p.data) || !isHexDigit(p.data[p.pos]) || !isHexDigit(p.data[p.pos+1]) {
				return nil, p.errf("malformed \\x escape")
			}
			n, _ := strconv.ParseUint(string(p.data[p.pos:p.pos+2]), 16, 8)
			out = append(out, byte(n))
			p.pos += 2
		case 'z':
			for p.pos < len(p.data) && strings.IndexByte(" \t\r\n", p.data[p.pos]) >= 0 {
				p.pos++
			}
		default:
			if e >= '0' && e <= '9' {
				n, digits := int(e-'0'), 1
				for digits < 3 && p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
					n = n*10 + int(p.data[p.pos]-'0')
					p.pos++
					digits++
				}
				if n > 255 {
					return nil, p.errf("decimal escape too large")
				}
				out = append(out, byte(n))
			} else if isIdentChar(e) {
				return nil, p.errf("unknown escape \\%c", e)
			} else {
				out = append(out, e) // \" \' \\ and other punctuation stand for themselves
			}
		}
	}
}

func (p *luaParser) table(depth int) (any, error) {
	if depth > luaMaxDepth {
		return nil, p.errf("tables nest deeper than %d levels", luaMaxDepth)
	}
	p.pos++ // {
	t := newLuaTable()
	pos := 0
	for {
		if err := p.skipSpace(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.data) {
			return nil, p.errf("unterminated table")
		}
		if p.consume('}') {
			return t, nil
		}

		switch c := p.data[p.pos]; {
		case c == '[':
			if p.longBracketLevel(p.pos) >= 0 {
				return nil, p.errf("long strings are not allowed")
			}
			p.pos++
			key, err := p.value(depth)
			if err != nil {
				return nil, err
			}
			if err := p.skipSpace(); err != nil {
				return nil, err
			}
			if !p.consume(']') {
				return nil, p.errf("expected ']'")
			}
			if err := p.skipSpace(); err != nil {
				return nil, err
			}
			if !p.consume('=') || p.peekIs('=') {
				return nil, p.errf("expected '=' after table key")
			}
			v, err := p.value(depth)
			if err != nil {
				return nil, err
			}
			if err := t.setKey(key, v); err != nil {
				return nil, p.errf("%v", err)
			}
		case isIdentStart(c):
			save := p.pos
			name, _ := p.ident()
			if err := p.skipSpace(); err != nil {
				return nil, err
			}
			if p.peekIs('=') && !(p.pos+1 < len(p.data) && p.data[p.pos+1] == '=') {
				p.pos++
				v, err := p.value(depth)
				if err != nil {
					return nil, err
				}
				if v != nil {
					t.Str[name] = v
				}
			} else {
				p.pos = save // true / false / nil, or an error from value()
				v, err := p.value(depth)
				if err != nil {
					return nil, err
				}
				pos++
				if v != nil {
					t.Idx[pos] = v
				}
			}
		default:
			v, err := p.value(depth)
			if err != nil {
				return nil, err
			}
			pos++
			if v != nil {
				t.Idx[pos] = v
			}
		}

		if err := p.skipSpace(); err != nil {
			return nil, err
		}
		if p.consume(',') || p.consume(';') {
			continue
		}
		if p.peekIs('}') {
			continue
		}
		return nil, p.errf("expected ',' or '}' in table")
	}
}

func (t *luaTable) setKey(key, value any) error {
	switch k := key.(type) {
	case string:
		if value != nil {
			t.Str[k] = value
		}
	case float64:
		if k != math.Trunc(k) || math.Abs(k) > 1<<31 {
			return errors.New("table key is not an integer")
		}
		if value != nil {
			t.Idx[int(k)] = value
		}
	default:
		return errors.New("table keys must be strings or numbers")
	}
	return nil
}
