package jsoncodec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"
)

const maxNestingDepth = 10000

// ErrInvalidJSON is returned when JSON input fails structural or syntax validation.
var ErrInvalidJSON = errors.New("jsoncodec: invalid JSON")

// ReadAllAndTrim reads from r (capped to limit bytes when limit > 0) and returns
// whitespace-trimmed bytes.
func ReadAllAndTrim(r io.Reader, limit int64) ([]byte, error) {
	if r == nil {
		return nil, errors.New("jsoncodec: nil reader")
	}
	if limit > 0 {
		r = io.LimitReader(r, limit)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return bytes.TrimSpace(raw), nil
}

// RawValue reconstructs a valid, self-contained RawMessage from a jsonparser
// callback (value, dt). Because jsonparser strips outer quotes when
// dt == jsonparser.String, RawValue restores valid JSON string quoting and
// escaping; for Number, Boolean, Null, Object, and Array it copies the exact
// valid JSON bytes into an owned slice.
func RawValue(value []byte, dt jsonparser.ValueType) RawMessage {
	switch dt {
	case jsonparser.String:
		if isValidJSONStringInterior(value) {
			out := make([]byte, len(value)+2)
			out[0] = '"'
			copy(out[1:], value)
			out[len(out)-1] = '"'
			return RawMessage(out)
		}
		quoted, err := Marshal(string(value))
		if err != nil {
			return RawMessage(strconv.AppendQuote(nil, string(value)))
		}
		return RawMessage(quoted)
	case jsonparser.Null:
		return RawMessage("null")
	case jsonparser.Number, jsonparser.Boolean, jsonparser.Object, jsonparser.Array:
		out := make([]byte, len(value))
		copy(out, value)
		return RawMessage(out)
	default:
		if len(value) == 0 {
			return nil
		}
		out := make([]byte, len(value))
		copy(out, value)
		return RawMessage(out)
	}
}

// isValidJSONStringInterior reports whether b is already a valid RFC 8259 JSON
// string interior (the bytes between outer quotes as returned by jsonparser).
func isValidJSONStringInterior(b []byte) bool {
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c < 0x20 || c == '"' {
			return false
		}
		if c == '\\' {
			i++
			if i >= len(b) {
				return false
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if i+4 >= len(b) {
					return false
				}
				for j := 1; j <= 4; j++ {
					if !isHexDigit(b[i+j]) {
						return false
					}
				}
				i += 4
			default:
				return false
			}
		}
	}
	return true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// Valid reports whether data is a single valid RFC 8259 JSON value.
func Valid(data []byte) bool {
	pos, err := scanJSONValue(data, skipWS(data, 0), 0)
	if err != nil {
		return false
	}
	pos = skipWS(data, pos)
	return pos == len(data)
}

func skipWS(b []byte, i int) int {
	for i < len(b) && isJSONSpace(b[i]) {
		i++
	}
	return i
}

func scanJSONValue(b []byte, i, depth int) (int, error) {
	if depth > maxNestingDepth {
		return i, fmt.Errorf("%w: exceeded max nesting depth", ErrInvalidJSON)
	}
	if i >= len(b) {
		return i, fmt.Errorf("%w: unexpected end of input", ErrInvalidJSON)
	}
	switch b[i] {
	case '{':
		return scanJSONObject(b, i+1, depth+1)
	case '[':
		return scanJSONArray(b, i+1, depth+1)
	case '"':
		return scanJSONString(b, i+1)
	case 't':
		if i+4 <= len(b) && b[i+1] == 'r' && b[i+2] == 'u' && b[i+3] == 'e' {
			return i + 4, nil
		}
		return i, fmt.Errorf("%w: invalid literal", ErrInvalidJSON)
	case 'f':
		if i+5 <= len(b) && b[i+1] == 'a' && b[i+2] == 'l' && b[i+3] == 's' && b[i+4] == 'e' {
			return i + 5, nil
		}
		return i, fmt.Errorf("%w: invalid literal", ErrInvalidJSON)
	case 'n':
		if i+4 <= len(b) && b[i+1] == 'u' && b[i+2] == 'l' && b[i+3] == 'l' {
			return i + 4, nil
		}
		return i, fmt.Errorf("%w: invalid literal", ErrInvalidJSON)
	default:
		if b[i] == '-' || (b[i] >= '0' && b[i] <= '9') {
			return scanJSONNumber(b, i)
		}
		return i, fmt.Errorf("%w: unexpected character %q", ErrInvalidJSON, b[i])
	}
}

func scanJSONObject(b []byte, i, depth int) (int, error) {
	i = skipWS(b, i)
	if i >= len(b) {
		return i, fmt.Errorf("%w: unterminated object", ErrInvalidJSON)
	}
	if b[i] == '}' {
		return i + 1, nil
	}
	for {
		if i >= len(b) || b[i] != '"' {
			return i, fmt.Errorf("%w: expected object key string", ErrInvalidJSON)
		}
		var err error
		i, err = scanJSONString(b, i+1)
		if err != nil {
			return i, err
		}
		i = skipWS(b, i)
		if i >= len(b) || b[i] != ':' {
			return i, fmt.Errorf("%w: expected ':' after object key", ErrInvalidJSON)
		}
		i = skipWS(b, i+1)
		i, err = scanJSONValue(b, i, depth)
		if err != nil {
			return i, err
		}
		i = skipWS(b, i)
		if i >= len(b) {
			return i, fmt.Errorf("%w: unterminated object", ErrInvalidJSON)
		}
		if b[i] == '}' {
			return i + 1, nil
		}
		if b[i] != ',' {
			return i, fmt.Errorf("%w: expected ',' or '}' in object", ErrInvalidJSON)
		}
		i = skipWS(b, i+1)
	}
}

func scanJSONArray(b []byte, i, depth int) (int, error) {
	i = skipWS(b, i)
	if i >= len(b) {
		return i, fmt.Errorf("%w: unterminated array", ErrInvalidJSON)
	}
	if b[i] == ']' {
		return i + 1, nil
	}
	for {
		var err error
		i, err = scanJSONValue(b, i, depth)
		if err != nil {
			return i, err
		}
		i = skipWS(b, i)
		if i >= len(b) {
			return i, fmt.Errorf("%w: unterminated array", ErrInvalidJSON)
		}
		if b[i] == ']' {
			return i + 1, nil
		}
		if b[i] != ',' {
			return i, fmt.Errorf("%w: expected ',' or ']' in array", ErrInvalidJSON)
		}
		i = skipWS(b, i+1)
	}
}

func scanJSONString(b []byte, i int) (int, error) {
	for i < len(b) {
		c := b[i]
		if c == '"' {
			return i + 1, nil
		}
		if c < 0x20 {
			return i, fmt.Errorf("%w: unescaped control character in string", ErrInvalidJSON)
		}
		if c == '\\' {
			i++
			if i >= len(b) {
				return i, fmt.Errorf("%w: unterminated escape sequence", ErrInvalidJSON)
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= len(b) {
					return i, fmt.Errorf("%w: truncated unicode escape", ErrInvalidJSON)
				}
				for j := 1; j <= 4; j++ {
					if !isHexDigit(b[i+j]) {
						return i + j, fmt.Errorf("%w: invalid hex digit in unicode escape", ErrInvalidJSON)
					}
				}
				i += 5
			default:
				return i, fmt.Errorf("%w: invalid escape character %q", ErrInvalidJSON, b[i])
			}
			continue
		}
		i++
	}
	return i, fmt.Errorf("%w: unterminated string", ErrInvalidJSON)
}

func scanJSONNumber(b []byte, i int) (int, error) {
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i >= len(b) {
		return i, fmt.Errorf("%w: invalid number", ErrInvalidJSON)
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return i, fmt.Errorf("%w: invalid number", ErrInvalidJSON)
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return i, fmt.Errorf("%w: invalid fractional number", ErrInvalidJSON)
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return i, fmt.Errorf("%w: invalid exponent in number", ErrInvalidJSON)
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i, nil
}

// DecodeObject walks a JSON object using buger/jsonparser. A JSON null value
// is treated as a no-op (matching Go JSON struct unmarshaling semantics).
// Keys containing backslash escapes are automatically unescaped before invoking fn.
func DecodeObject(data []byte, fn func(key, value []byte, dt jsonparser.ValueType) error) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return fmt.Errorf("%w: expected JSON object", ErrInvalidJSON)
	}
	var keyScratch []byte
	var cbErr error
	err := jsonparser.ObjectEach(trimmed, func(key, value []byte, dt jsonparser.ValueType, _ int) error {
		if cbErr != nil {
			return cbErr
		}
		if dt == jsonparser.Unknown {
			cbErr = fmt.Errorf("%w: unknown value type for key %q", ErrInvalidJSON, string(key))
			return cbErr
		}
		if bytes.IndexByte(key, '\\') >= 0 {
			unesc, uErr := jsonparser.Unescape(key, keyScratch[:0])
			if uErr != nil {
				cbErr = uErr
				return cbErr
			}
			keyScratch = unesc
			key = unesc
		}
		if err := fn(key, value, dt); err != nil {
			cbErr = err
			return err
		}
		return nil
	})
	if cbErr != nil {
		return cbErr
	}
	return err
}

// DecodeObjectStrict validates RFC 8259 syntax before walking the JSON object.
// Prefer this for untrusted external inputs (HTTP bodies, JSON-RPC frames, config files).
func DecodeObjectStrict(data []byte, fn func(key, value []byte, dt jsonparser.ValueType) error) error {
	trimmed := bytes.TrimSpace(data)
	if !Valid(trimmed) {
		return ErrInvalidJSON
	}
	return DecodeObject(trimmed, fn)
}

// DecodeArray walks a JSON array using buger/jsonparser. A JSON null value is
// treated as a no-op.
func DecodeArray(data []byte, fn func(value []byte, dt jsonparser.ValueType) error) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return fmt.Errorf("%w: expected JSON array", ErrInvalidJSON)
	}
	var cbErr error
	_, err := jsonparser.ArrayEach(trimmed, func(value []byte, dt jsonparser.ValueType, _ int, elemErr error) {
		if cbErr != nil {
			return
		}
		if elemErr != nil {
			cbErr = elemErr
			return
		}
		if dt == jsonparser.Unknown {
			cbErr = fmt.Errorf("%w: unknown array element type", ErrInvalidJSON)
			return
		}
		if err := fn(value, dt); err != nil {
			cbErr = err
		}
	})
	if cbErr != nil {
		return cbErr
	}
	return err
}

// String decodes a JSON string (or null -> "") from a jsonparser callback.
func String(value []byte, dt jsonparser.ValueType, scratch *[]byte) (string, error) {
	switch dt {
	case jsonparser.String:
		if len(value) == 0 {
			return "", nil
		}
		if bytes.IndexByte(value, '\\') < 0 {
			return string(value), nil
		}
		var buf []byte
		if scratch != nil {
			buf = (*scratch)[:0]
		}
		unesc, err := jsonparser.Unescape(value, buf)
		if err != nil {
			return "", err
		}
		if scratch != nil {
			*scratch = unesc
		}
		return string(unesc), nil
	case jsonparser.Null:
		return "", nil
	default:
		return "", fmt.Errorf("jsoncodec: expected string, got %s", dt)
	}
}

// StringPtr decodes a JSON string or null into *string.
func StringPtr(value []byte, dt jsonparser.ValueType, scratch *[]byte) (*string, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	s, err := String(value, dt, scratch)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// Int decodes a JSON integer (or null -> 0).
func Int(value []byte, dt jsonparser.ValueType) (int, error) {
	v, err := Int64(value, dt)
	return int(v), err
}

// IntPtr decodes a JSON integer or null into *int.
func IntPtr(value []byte, dt jsonparser.ValueType) (*int, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	v, err := Int(value, dt)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// Int64 decodes a JSON integer (or null -> 0).
func Int64(value []byte, dt jsonparser.ValueType) (int64, error) {
	switch dt {
	case jsonparser.Null:
		return 0, nil
	case jsonparser.Number:
		return jsonparser.ParseInt(value)
	default:
		return 0, fmt.Errorf("jsoncodec: expected number, got %s", dt)
	}
}

// Int64Ptr decodes a JSON integer or null into *int64.
func Int64Ptr(value []byte, dt jsonparser.ValueType) (*int64, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	v, err := Int64(value, dt)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// Uint64 decodes a JSON unsigned integer (or null -> 0).
func Uint64(value []byte, dt jsonparser.ValueType) (uint64, error) {
	switch dt {
	case jsonparser.Null:
		return 0, nil
	case jsonparser.Number:
		return strconv.ParseUint(string(value), 10, 64)
	default:
		return 0, fmt.Errorf("jsoncodec: expected unsigned number, got %s", dt)
	}
}

// Float64 decodes a JSON number (or null -> 0).
func Float64(value []byte, dt jsonparser.ValueType) (float64, error) {
	switch dt {
	case jsonparser.Null:
		return 0, nil
	case jsonparser.Number:
		return jsonparser.ParseFloat(value)
	default:
		return 0, fmt.Errorf("jsoncodec: expected number, got %s", dt)
	}
}

// Float64Ptr decodes a JSON number or null into *float64.
func Float64Ptr(value []byte, dt jsonparser.ValueType) (*float64, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	v, err := Float64(value, dt)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// Float32 decodes a JSON number (or null -> 0) as float32.
func Float32(value []byte, dt jsonparser.ValueType) (float32, error) {
	switch dt {
	case jsonparser.Null:
		return 0, nil
	case jsonparser.Number:
		v, err := strconv.ParseFloat(string(value), 32)
		return float32(v), err
	default:
		return 0, fmt.Errorf("jsoncodec: expected number, got %s", dt)
	}
}

// Bool decodes a JSON boolean (or null -> false).
func Bool(value []byte, dt jsonparser.ValueType) (bool, error) {
	switch dt {
	case jsonparser.Null:
		return false, nil
	case jsonparser.Boolean:
		return jsonparser.ParseBoolean(value)
	default:
		return false, fmt.Errorf("jsoncodec: expected boolean, got %s", dt)
	}
}

// BoolPtr decodes a JSON boolean or null into *bool.
func BoolPtr(value []byte, dt jsonparser.ValueType) (*bool, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	v, err := Bool(value, dt)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// DecodeTime decodes a JSON timestamp string (RFC3339Nano / RFC3339) or null/empty
// into a time.Time.
func DecodeTime(raw []byte, dt jsonparser.ValueType) (time.Time, error) {
	switch dt {
	case jsonparser.Null:
		return time.Time{}, nil
	case jsonparser.String:
		s, err := String(raw, dt, nil)
		if err != nil {
			return time.Time{}, err
		}
		if strings.TrimSpace(s) == "" {
			return time.Time{}, nil
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t, nil
		}
		return time.Parse(time.RFC3339, s)
	default:
		return time.Time{}, fmt.Errorf("jsoncodec: expected time string or null, got %s", dt)
	}
}

// DecodeTimePtr decodes a JSON timestamp string (RFC3339Nano / RFC3339) or null/empty
// into a *time.Time.
func DecodeTimePtr(raw []byte, dt jsonparser.ValueType) (*time.Time, error) {
	switch dt {
	case jsonparser.Null:
		return nil, nil
	case jsonparser.String:
		s, err := String(raw, dt, nil)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(s) == "" {
			return nil, nil
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t, err = time.Parse(time.RFC3339, s)
			if err != nil {
				return nil, err
			}
		}
		return &t, nil
	default:
		return nil, fmt.Errorf("jsoncodec: expected time string or null, got %s", dt)
	}
}

// DecodeStringSlice decodes a top-level JSON string array (or null -> nil).
func DecodeStringSlice(data []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, fmt.Errorf("%w: expected JSON array", ErrInvalidJSON)
	}
	return StringSlice(trimmed, jsonparser.Array, nil)
}

// StringSlice decodes a JSON array of strings (or null -> nil) from a callback value.
func StringSlice(value []byte, dt jsonparser.ValueType, scratch *[]byte) ([]string, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Array {
		return nil, fmt.Errorf("jsoncodec: expected string array, got %s", dt)
	}
	out := make([]string, 0)
	if err := DecodeArray(value, func(elem []byte, elemType jsonparser.ValueType) error {
		s, err := String(elem, elemType, scratch)
		if err != nil {
			return err
		}
		out = append(out, s)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeFloat32Slice decodes a top-level JSON number array into []float32 (or null -> nil).
func DecodeFloat32Slice(data []byte) ([]float32, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, fmt.Errorf("%w: expected JSON array", ErrInvalidJSON)
	}
	return Float32Slice(trimmed, jsonparser.Array)
}

// Float32Slice decodes a JSON array of numbers into []float32 (or null -> nil).
func Float32Slice(value []byte, dt jsonparser.ValueType) ([]float32, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Array {
		return nil, fmt.Errorf("jsoncodec: expected float32 array, got %s", dt)
	}
	out := make([]float32, 0)
	if err := DecodeArray(value, func(elem []byte, elemType jsonparser.ValueType) error {
		v, err := Float32(elem, elemType)
		if err != nil {
			return err
		}
		out = append(out, v)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeIntMap decodes a top-level JSON object of integer values into map[string]int.
func DecodeIntMap(data []byte) (map[string]int, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, fmt.Errorf("%w: expected JSON object", ErrInvalidJSON)
	}
	return IntMap(trimmed, jsonparser.Object)
}

// IntMap decodes a JSON object of integer values into map[string]int.
func IntMap(value []byte, dt jsonparser.ValueType) (map[string]int, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("jsoncodec: expected object for map[string]int, got %s", dt)
	}
	out := make(map[string]int)
	if err := DecodeObject(value, func(k, v []byte, vdt jsonparser.ValueType) error {
		n, err := Int(v, vdt)
		if err != nil {
			return err
		}
		out[string(k)] = n
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeInt64Map decodes a top-level JSON object of int64 values into map[string]int64.
func DecodeInt64Map(data []byte) (map[string]int64, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, fmt.Errorf("%w: expected JSON object", ErrInvalidJSON)
	}
	return Int64Map(trimmed, jsonparser.Object)
}

// Int64Map decodes a JSON object of int64 values into map[string]int64.
func Int64Map(value []byte, dt jsonparser.ValueType) (map[string]int64, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("jsoncodec: expected object for map[string]int64, got %s", dt)
	}
	out := make(map[string]int64)
	if err := DecodeObject(value, func(k, v []byte, vdt jsonparser.ValueType) error {
		n, err := Int64(v, vdt)
		if err != nil {
			return err
		}
		out[string(k)] = n
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeStringMap decodes a top-level JSON object of string values into map[string]string.
func DecodeStringMap(data []byte) (map[string]string, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, fmt.Errorf("%w: expected JSON object", ErrInvalidJSON)
	}
	return StringMap(trimmed, jsonparser.Object)
}

// StringMap decodes a JSON object of string values into map[string]string.
func StringMap(value []byte, dt jsonparser.ValueType) (map[string]string, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("jsoncodec: expected object for map[string]string, got %s", dt)
	}
	out := make(map[string]string)
	var scratch []byte
	if err := DecodeObject(value, func(k, v []byte, vdt jsonparser.ValueType) error {
		s, err := String(v, vdt, &scratch)
		if err != nil {
			return err
		}
		out[string(k)] = s
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeRawMap decodes a top-level JSON object into map[string]RawMessage.
func DecodeRawMap(data []byte) (map[string]RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty input", ErrInvalidJSON)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, fmt.Errorf("%w: expected JSON object", ErrInvalidJSON)
	}
	return RawMap(trimmed, jsonparser.Object)
}

// RawMap decodes a JSON object into map[string]RawMessage preserving all value types.
func RawMap(value []byte, dt jsonparser.ValueType) (map[string]RawMessage, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("jsoncodec: expected object for map[string]RawMessage, got %s", dt)
	}
	out := make(map[string]RawMessage)
	if err := DecodeObject(value, func(k, v []byte, vdt jsonparser.ValueType) error {
		out[string(k)] = RawValue(v, vdt)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeAny decodes any valid JSON document into Go generic values
// (nil, bool, float64, string, []any, map[string]any), matching stdlib
// encoding/json.Unmarshal into any.
func DecodeAny(data []byte) (any, error) {
	trimmed := bytes.TrimSpace(data)
	if !Valid(trimmed) {
		return nil, ErrInvalidJSON
	}
	val, dt, _, err := jsonparser.Get(trimmed)
	if err != nil {
		return nil, err
	}
	return decodeAnyDepth(val, dt, 0)
}

// DecodeAnyValue decodes a single jsonparser callback value into Go generic values.
func DecodeAnyValue(value []byte, dt jsonparser.ValueType) (any, error) {
	return decodeAnyDepth(value, dt, 0)
}

func decodeAnyDepth(value []byte, dt jsonparser.ValueType, depth int) (any, error) {
	if depth > maxNestingDepth {
		return nil, fmt.Errorf("%w: exceeded max nesting depth", ErrInvalidJSON)
	}
	switch dt {
	case jsonparser.Null:
		return nil, nil
	case jsonparser.Boolean:
		return jsonparser.ParseBoolean(value)
	case jsonparser.Number:
		return jsonparser.ParseFloat(value)
	case jsonparser.String:
		return String(value, dt, nil)
	case jsonparser.Array:
		out := make([]any, 0)
		if err := DecodeArray(value, func(elem []byte, elemType jsonparser.ValueType) error {
			v, err := decodeAnyDepth(elem, elemType, depth+1)
			if err != nil {
				return err
			}
			out = append(out, v)
			return nil
		}); err != nil {
			return nil, err
		}
		return out, nil
	case jsonparser.Object:
		out := make(map[string]any)
		if err := DecodeObject(value, func(k, v []byte, vdt jsonparser.ValueType) error {
			dv, err := decodeAnyDepth(v, vdt, depth+1)
			if err != nil {
				return err
			}
			out[string(k)] = dv
			return nil
		}); err != nil {
			return nil, err
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: unsupported value type %s", ErrInvalidJSON, dt)
	}
}

// DecodeMap decodes a top-level JSON object (or null -> nil) into map[string]any.
func DecodeMap(data []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(data)
	if !Valid(trimmed) {
		return nil, ErrInvalidJSON
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: expected JSON object", ErrInvalidJSON)
	}
	return DecodeMapValue(trimmed, jsonparser.Object)
}

// DecodeMapValue decodes a JSON object callback value (or null -> nil) into map[string]any.
func DecodeMapValue(value []byte, dt jsonparser.ValueType) (map[string]any, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("jsoncodec: expected JSON object, got %s", dt)
	}
	v, err := decodeAnyDepth(value, jsonparser.Object, 0)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("jsoncodec: expected map[string]any")
	}
	return m, nil
}
