// Package protocol holds the PeerPulse wire rules: strict JSON, canonical
// encoding, task and attachment validation, and file receipts.
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Error is a validation failure. The relay answers these with a generic 400.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func errf(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

// Raw is already-encoded JSON that Encode writes unchanged.
type Raw []byte

// ParseJSON decodes one UTF-8 JSON document. Duplicate object keys, invalid
// UTF-8 and trailing data are refused. Numbers are kept as json.Number.
func ParseJSON(raw []byte) (any, error) {
	bad := errf("Expected a valid UTF-8 JSON document.")
	if !utf8.Valid(raw) {
		return nil, bad
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err != nil {
		if pe, ok := err.(*Error); ok {
			return nil, pe
		}
		return nil, bad
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, bad
	}
	return v, nil
}

func parseValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		m := map[string]any{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			k, ok := kt.(string)
			if !ok {
				return nil, io.ErrUnexpectedEOF
			}
			if _, dup := m[k]; dup {
				return nil, errf("Duplicate JSON keys are not allowed.")
			}
			if m[k], err = parseValue(dec); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token()
		return m, err
	case '[':
		a := []any{}
		for dec.More() {
			v, err := parseValue(dec)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		_, err := dec.Token()
		return a, err
	}
	return nil, io.ErrUnexpectedEOF
}

// Encode writes canonical JSON: sorted keys, no spaces, ASCII only. The form
// is byte-identical to what PeerPulse 0.3 (Python) stored, so idempotent
// sends still match across an upgrade.
func Encode(v any) []byte {
	var b bytes.Buffer
	encode(&b, v)
	return b.Bytes()
}

// Indent returns Encode(v) pretty-printed for terminals and config files.
func Indent(v any) []byte {
	var b bytes.Buffer
	_ = json.Indent(&b, Encode(v), "", "  ")
	b.WriteByte('\n')
	return b.Bytes()
}

func encode(b *bytes.Buffer, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case Raw:
		b.Write(t)
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case string:
		encodeString(b, t)
	case json.Number:
		b.WriteString(t.String())
	case int:
		b.WriteString(strconv.Itoa(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case float64:
		s := strconv.FormatFloat(t, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		b.WriteString(s)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			encodeString(b, k)
			b.WriteByte(':')
			encode(b, t[k])
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, x := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			encode(b, x)
		}
		b.WriteByte(']')
	case []string:
		a := make([]any, len(t))
		for i, x := range t {
			a[i] = x
		}
		encode(b, a)
	case []map[string]any:
		a := make([]any, len(t))
		for i, x := range t {
			a[i] = x
		}
		encode(b, a)
	default:
		panic(fmt.Sprintf("protocol.Encode: unsupported type %T", v))
	}
}

func encodeString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r >= 0x20 && r <= 0x7e:
			b.WriteRune(r)
		case r >= 0x10000:
			r -= 0x10000
			fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(b, `\u%04x`, r)
		}
	}
	b.WriteByte('"')
}

// IsInt reports whether v is a JSON integer and returns it.
func IsInt(v any) (int64, bool) {
	switch i := v.(type) {
	case int:
		return int64(i), true
	case int64:
		return i, true
	}
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(n.String(), ".eE") {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// Keys reports whether m has exactly the given keys.
func Keys(m map[string]any, want ...string) bool {
	if len(m) != len(want) {
		return false
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}
