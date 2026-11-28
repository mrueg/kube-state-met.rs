package main

// JSON with the shape Python's json module gives it, so the recorded test
// tables stay byte for byte what they were when Python wrote them: objects
// keep their key order, integers and floats stay distinct (1 vs 1.0, floats
// in Python's repr), and strings are escaped as json.dump escapes them.

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Obj is a JSON object that keeps its key order (a Python dict).
type Obj struct {
	keys []string
	m    map[string]any
}

func newObj(kv ...any) *Obj {
	o := &Obj{m: map[string]any{}}
	for i := 0; i+1 < len(kv); i += 2 {
		o.Set(kv[i].(string), kv[i+1])
	}
	return o
}

func (o *Obj) Get(k string) (any, bool) {
	v, ok := o.m[k]
	return v, ok
}

// Set replaces a value in place or appends a new key, as a dict does.
func (o *Obj) Set(k string, v any) {
	if _, ok := o.m[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.m[k] = v
}

// Pop removes a key and returns its value.
func (o *Obj) Pop(k string) (any, bool) {
	v, ok := o.m[k]
	if ok {
		delete(o.m, k)
		o.keys = slices.DeleteFunc(o.keys, func(x string) bool { return x == k })
	}
	return v, ok
}

func (o *Obj) Keys() []string { return o.keys }

// pyInt is a JSON integer kept as its digits (Python ints are unbounded).
type pyInt string

// pyFloat is a float written as Python's repr writes it.
type pyFloat float64

// decodePy reads one JSON value with Python's types.
func decodePy(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch v := t.(type) {
	case json.Delim:
		switch v {
		case '{':
			o := newObj()
			for d.More() {
				kt, err := d.Token()
				if err != nil {
					return nil, err
				}
				val, err := decodePy(d)
				if err != nil {
					return nil, err
				}
				o.Set(kt.(string), val)
			}
			_, err := d.Token()
			return o, err
		case '[':
			a := []any{}
			for d.More() {
				val, err := decodePy(d)
				if err != nil {
					return nil, err
				}
				a = append(a, val)
			}
			_, err := d.Token()
			return a, err
		}
		return nil, fmt.Errorf("unexpected %v", v)
	case json.Number:
		if strings.ContainsAny(string(v), ".eE") {
			f, _ := strconv.ParseFloat(string(v), 64) // out of range: ±Inf, as Python
			return pyFloat(f), nil
		}
		return pyInt(v), nil
	default:
		return v, nil // string, bool, nil
	}
}

func parsePy(s string) (any, error) {
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	v, err := decodePy(d)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data after JSON value")
	}
	return v, nil
}

// pyRepr formats a float as Python's repr does.
func pyRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // shortest round-trip digits
	mant, exp, _ := strings.Cut(e, "e")
	x, _ := strconv.Atoi(exp)
	if -4 <= x && x < 16 {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	sign := "+"
	if x < 0 {
		sign, x = "-", -x
	}
	return fmt.Sprintf("%se%s%02d", mant, sign, x)
}

// pyEncoder writes JSON as Python's json.dumps does.
type pyEncoder struct {
	b        strings.Builder
	indent   string // "" for compact (", " and ": " separators)
	ascii    bool   // ensure_ascii
	sortKeys bool
}

func (e *pyEncoder) str(s string) {
	e.b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			e.b.WriteString(`\"`)
		case '\\':
			e.b.WriteString(`\\`)
		case '\n':
			e.b.WriteString(`\n`)
		case '\r':
			e.b.WriteString(`\r`)
		case '\t':
			e.b.WriteString(`\t`)
		case '\b':
			e.b.WriteString(`\b`)
		case '\f':
			e.b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20 || (e.ascii && r >= 0x7f && r < 0x10000):
				fmt.Fprintf(&e.b, `\u%04x`, r)
			case e.ascii && r >= 0x10000:
				r -= 0x10000
				fmt.Fprintf(&e.b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			default:
				e.b.WriteRune(r)
			}
		}
	}
	e.b.WriteByte('"')
}

func (e *pyEncoder) nl(level int) {
	if e.indent != "" {
		e.b.WriteByte('\n')
		e.b.WriteString(strings.Repeat(e.indent, level))
	}
}

func (e *pyEncoder) sep() {
	if e.indent != "" {
		e.b.WriteByte(',')
	} else {
		e.b.WriteString(", ")
	}
}

func (e *pyEncoder) value(v any, level int) {
	switch v := v.(type) {
	case nil:
		e.b.WriteString("null")
	case bool:
		e.b.WriteString(strconv.FormatBool(v))
	case string:
		e.str(v)
	case int:
		e.b.WriteString(strconv.Itoa(v))
	case pyInt:
		e.b.WriteString(string(v))
	case pyFloat:
		e.b.WriteString(pyRepr(float64(v)))
	case float64:
		e.b.WriteString(pyRepr(v))
	case []string:
		a := make([]any, len(v))
		for i, s := range v {
			a[i] = s
		}
		e.value(a, level)
	case []any:
		if len(v) == 0 {
			e.b.WriteString("[]")
			return
		}
		e.b.WriteByte('[')
		for i, x := range v {
			if i > 0 {
				e.sep()
			}
			e.nl(level + 1)
			e.value(x, level+1)
		}
		e.nl(level)
		e.b.WriteByte(']')
	case *Obj:
		if len(v.keys) == 0 {
			e.b.WriteString("{}")
			return
		}
		keys := v.keys
		if e.sortKeys {
			keys = slices.Sorted(slices.Values(keys))
		}
		e.b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				e.sep()
			}
			e.nl(level + 1)
			e.str(k)
			e.b.WriteString(": ")
			e.value(v.m[k], level+1)
		}
		e.nl(level)
		e.b.WriteByte('}')
	default:
		panic(fmt.Sprintf("pyjson: unsupported %T", v))
	}
}

// dumpPy is json.dumps(v, indent=..., ensure_ascii=..., sort_keys=...).
func dumpPy(v any, indent string, ascii, sortKeys bool) string {
	e := &pyEncoder{indent: indent, ascii: ascii, sortKeys: sortKeys}
	e.value(v, 0)
	return e.b.String()
}

// validUTF8 replaces each invalid byte with U+FFFD.
func validUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var s strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		s.WriteRune(r)
		b = b[n:]
	}
	return s.String()
}
