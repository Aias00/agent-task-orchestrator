// Package contract owns ATO's JSON validation, canonical bytes and frozen contracts.
package contract

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const MaxJSONBytes = 16 << 20

// Python 3.12's default decimal limit counts digits excluding the sign.
// The nesting limit bounds parsing independently of the Go stack.
const maxIntegerDigits = 4300
const maxJSONDepth = 1000

type object = map[string]any

func (Codec) StrictObject(data []byte, code ports.ErrorCode) (ports.JSONDocument, error) {
	if _, err := parseObject(data, code); err != nil {
		return nil, err
	}
	return bytes.Clone(data), nil
}

func (Codec) CanonicalJSON(data ports.JSONDocument) ([]byte, error) {
	return CanonicalJSON(data)
}

func CanonicalJSON(data ports.JSONDocument) ([]byte, error) {
	value, err := parse(data, ports.ErrInvalidJSON)
	if err != nil {
		return nil, err
	}
	return Encode(value)
}

func parseObject(data []byte, code ports.ErrorCode) (object, error) {
	return decodeObject(data, code, false)
}

// ParseObject parses a strict JSON object and retains the original number tokens.
func ParseObject(data []byte, code ports.ErrorCode) (map[string]any, error) {
	return decodeObject(data, code, true)
}

func decodeObject(data []byte, code ports.ErrorCode, useNumber bool) (object, error) {
	value, err := parseJSON(data, code, useNumber)
	if err != nil {
		return nil, err
	}
	obj, ok := value.(object)
	if !ok {
		return nil, Error(code, nil)
	}
	return obj, nil
}

func parse(data []byte, code ports.ErrorCode) (any, error) {
	return parseJSON(data, code, false)
}

func parseJSON(data []byte, code ports.ErrorCode, useNumber bool) (any, error) {
	bad := Error(code, nil)
	if len(data) > MaxJSONBytes || !utf8.Valid(data) || !validSurrogateEscapes(data) {
		return nil, bad
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	v, err := readValue(d, 0, bad, useNumber)
	if err != nil {
		return nil, bad
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, bad
	}
	return v, nil
}

// encoding/json substitutes U+FFFD for unpaired escaped surrogates. Check the
// escape pairs before any string or key reaches the decoder.
func validSurrogateEscapes(data []byte) bool {
	inString := false
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '"':
			inString = !inString
		case '\\':
			if !inString || i+1 >= len(data) {
				continue
			}
			i++
			if data[i] != 'u' || i+4 >= len(data) {
				continue
			}
			n, err := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
			if err != nil {
				return false
			}
			i += 4
			if n < 0xd800 || n > 0xdfff {
				continue
			}
			if n > 0xdbff || i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

func readValue(d *json.Decoder, depth int, bad error, useNumber bool) (any, error) {
	token, err := d.Token()
	if err != nil || depth > maxJSONDepth {
		return nil, bad
	}
	switch token {
	case json.Delim('{'):
		obj := make(object)
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, bad
			}
			if _, duplicate := obj[name]; duplicate {
				return nil, bad
			}
			obj[name], err = readValue(d, depth+1, bad, useNumber)
			if err != nil {
				return nil, err
			}
		}
		if last, err := d.Token(); err != nil || last != json.Delim('}') {
			return nil, bad
		}
		return obj, nil
	case json.Delim('['):
		items := []any{}
		for d.More() {
			value, err := readValue(d, depth+1, bad, useNumber)
			if err != nil {
				return nil, err
			}
			items = append(items, value)
		}
		if last, err := d.Token(); err != nil || last != json.Delim(']') {
			return nil, bad
		}
		return items, nil
	}
	switch n := token.(type) {
	case json.Delim:
		return nil, bad
	case json.Number:
		s := string(n)
		if strings.ContainsAny(s, ".eE") {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
				return nil, bad
			}
			if !useNumber {
				return f, nil
			}
		}
		if len(strings.TrimPrefix(s, "-")) > maxIntegerDigits {
			return nil, bad
		}
		if s == "-0" && !useNumber {
			return json.Number("0"), nil
		}
	}
	return token, nil
}

// Encode writes explicitly assembled JSON objects and arrays, typed scalars,
// and validated raw documents. Structs are rejected to keep wire shape explicit.
func Encode(value any) (ports.JSONDocument, error) {
	return appendValue(nil, reflect.ValueOf(value), 0)
}

func appendValue(dst []byte, value reflect.Value, depth int) ([]byte, error) {
	if depth > maxJSONDepth {
		return nil, Error(ports.ErrInvalidJSON, nil)
	}
	for indirections := 0; value.IsValid() && (value.Kind() == reflect.Pointer || value.Kind() == reflect.Interface); indirections++ {
		if indirections > maxJSONDepth {
			return nil, Error(ports.ErrInvalidJSON, nil)
		}
		value = value.Elem()
	}
	if !value.IsValid() {
		return append(dst, "null"...), nil
	}
	if value.CanInterface() {
		switch v := value.Interface().(type) {
		case json.RawMessage:
			if v == nil {
				return append(dst, "null"...), nil
			}
			return appendDocument(dst, v, depth)
		case json.Number:
			if v != "-0" && integerLiteral(string(v)) {
				return append(dst, v...), nil
			}
			if v == "-0" {
				return append(dst, '0'), nil
			}
			parsed, err := parse([]byte(v), ports.ErrInvalidJSON)
			if f, ok := parsed.(float64); err == nil && ok {
				return appendFloat(dst, f)
			}
			return nil, Error(ports.ErrInvalidJSON, nil)
		}
	}
	switch value.Kind() {
	case reflect.Bool:
		return strconv.AppendBool(dst, value.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.AppendInt(dst, value.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.AppendUint(dst, value.Uint(), 10), nil
	case reflect.Float64:
		return appendFloat(dst, value.Float())
	case reflect.String:
		return appendString(dst, value.String())
	case reflect.Map:
		if value.Type().Key().Kind() == reflect.String {
			return appendObject(dst, value, depth)
		}
	case reflect.Slice, reflect.Array:
		if value.Kind() == reflect.Slice && value.IsNil() {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		for i := 0; i < value.Len(); i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			var err error
			dst, err = appendValue(dst, value.Index(i), depth+1)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	}
	return nil, Error(ports.ErrInvalidJSON, nil)
}

func appendDocument(dst []byte, doc ports.JSONDocument, depth int) ([]byte, error) {
	value, err := parse(doc, ports.ErrInvalidJSON)
	if err != nil {
		return nil, err
	}
	return appendValue(dst, reflect.ValueOf(value), depth)
}

func appendObject(dst []byte, obj reflect.Value, depth int) ([]byte, error) {
	if obj.IsNil() {
		return append(dst, "null"...), nil
	}
	keys := obj.MapKeys()
	slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
	dst = append(dst, '{')
	for i, key := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}
		var err error
		dst, err = appendString(dst, key.String())
		if err != nil {
			return nil, err
		}
		dst, err = appendValue(append(dst, ':'), obj.MapIndex(key), depth+1)
		if err != nil {
			return nil, err
		}
	}
	return append(dst, '}'), nil
}

func integerLiteral(s string) bool {
	s = strings.TrimPrefix(s, "-")
	if len(s) == 0 || len(s) > maxIntegerDigits || (s[0] == '0' && len(s) > 1) {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func appendFloat(dst []byte, f float64) ([]byte, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, Error(ports.ErrInvalidJSON, nil)
	}
	// Both formats use the shortest round-trip binary64 digits. Python selects
	// fixed notation for decimal exponents -4 through 15 inclusive.
	scientific := strconv.FormatFloat(f, 'e', -1, 64)
	_, exponent, _ := strings.Cut(scientific, "e")
	exp, _ := strconv.Atoi(exponent)
	if exp < -4 || exp >= 16 {
		return append(dst, scientific...), nil
	}
	fixed := strconv.FormatFloat(f, 'f', -1, 64)
	dst = append(dst, fixed...)
	if !strings.Contains(fixed, ".") {
		dst = append(dst, ".0"...)
	}
	return dst, nil
}

func appendString(dst []byte, s string) ([]byte, error) {
	if !utf8.ValidString(s) {
		return nil, Error(ports.ErrInvalidJSON, nil)
	}
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	for i := range len(s) {
		b := s[i]
		switch b {
		case '"', '\\':
			dst = append(dst, '\\', b)
		case '\b':
			dst = append(dst, `\b`...)
		case '\f':
			dst = append(dst, `\f`...)
		case '\n':
			dst = append(dst, `\n`...)
		case '\r':
			dst = append(dst, `\r`...)
		case '\t':
			dst = append(dst, `\t`...)
		default:
			if b < 32 {
				dst = append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&15])
			} else {
				dst = append(dst, b)
			}
		}
	}
	return append(dst, '"'), nil
}
