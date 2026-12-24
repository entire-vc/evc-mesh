package domain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	SharedResultVersion  = 1
	SharedResultMaxBytes = 1 << 20
	SharedResultMaxFiles = 8
	// Base64 encodes up to 1 MiB of bytes plus the bounded envelope/receipt.
	SharedResultMaxJSONBytes = 2 << 20
	sharedResultMaxDepth     = 64
)

// CanonicalSharedResultJSON implements the design v2 digest format. It is
// deliberately narrower than encoding/json: duplicate/non-ASCII keys, floats,
// invalid Unicode and integers outside int64 cannot be consented to.
func CanonicalSharedResultJSON(raw []byte) ([]byte, error) {
	if len(raw) > SharedResultMaxJSONBytes || !utf8.Valid(raw) {
		return nil, fmt.Errorf("invalid shared result JSON encoding or size")
	}
	if err := sharedResultUnicode(raw); err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var out bytes.Buffer
	if err := canonicalSharedResultValue(d, &out, 0); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("shared result JSON must contain exactly one value")
	}
	return out.Bytes(), nil
}

// DecodeSharedResultJSON also checks nested schemas. Callers must bound the
// HTTP body before decoding; this function supplies a second, fixed upper bound.
func DecodeSharedResultJSON(raw []byte, target any) error {
	canonical, err := CanonicalSharedResultJSON(raw)
	if err != nil {
		return err
	}
	if target == nil || reflect.TypeOf(target).Kind() != reflect.Pointer || reflect.ValueOf(target).IsNil() || bytes.Equal(canonical, []byte("null")) {
		return fmt.Errorf("shared result decoder requires a non-null value and target")
	}
	if err := sharedResultSchema(canonical, reflect.TypeOf(target)); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(canonical))
	d.DisallowUnknownFields()
	return d.Decode(target)
}

// Go's JSON decoder accepts case-insensitive field names and missing fields.
// Neither is a wire-schema match. Only fields explicitly tagged omitempty are
// optional. RawMessage is reserved for the exact scope/provenance JSON objects.
func sharedResultSchema(raw []byte, typ reflect.Type) error {
	for typ.Kind() == reflect.Pointer {
		if bytes.Equal(raw, []byte("null")) {
			return nil
		}
		typ = typ.Elem()
	}
	if typ == reflect.TypeFor[json.RawMessage]() {
		return nil
	}
	if bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("null shared result field")
	}
	if typ == reflect.TypeFor[uuid.UUID]() {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		id, err := uuid.Parse(value)
		if err != nil || id.String() != value {
			return fmt.Errorf("shared result UUID must use canonical spelling")
		}
		return nil
	}
	if reflect.PointerTo(typ).Implements(reflect.TypeFor[json.Unmarshaler]()) {
		return nil
	}
	switch typ.Kind() {
	case reflect.Struct:
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return err
		}
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			tag := field.Tag.Get("json")
			name, options, _ := strings.Cut(tag, ",")
			if name == "-" || !field.IsExported() {
				continue
			}
			if name == "" {
				return fmt.Errorf("shared result field needs an explicit JSON name")
			}
			value, ok := fields[name]
			if !ok {
				if options != "omitempty" {
					return fmt.Errorf("missing shared result field %s", name)
				}
				continue
			}
			if err := sharedResultSchema(value, field.Type); err != nil {
				return err
			}
			delete(fields, name)
		}
		if len(fields) != 0 {
			return fmt.Errorf("unknown shared result field")
		}
	case reflect.Slice, reflect.Array:
		if typ.Elem().Kind() == reflect.Uint8 {
			return nil // JSON base64 content, bounded again after decoding.
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		for _, item := range items {
			if err := sharedResultSchema(item, typ.Elem()); err != nil {
				return err
			}
		}
	}
	return nil
}

func SharedResultSHA256(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func SharedResultJSONDigest(value any) (canonical []byte, digest string, err error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, "", err
	}
	canonical, err = CanonicalSharedResultJSON(raw)
	if err != nil {
		return nil, "", err
	}
	return canonical, SharedResultSHA256(canonical), nil
}

func canonicalSharedResultValue(d *json.Decoder, out *bytes.Buffer, depth int) error {
	if depth > sharedResultMaxDepth {
		return fmt.Errorf("shared result JSON nesting limit")
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch v := token.(type) {
	case json.Delim:
		switch v {
		case '{':
			fields := make(map[string][]byte)
			for d.More() {
				keyToken, keyErr := d.Token()
				if keyErr != nil {
					return keyErr
				}
				key, ok := keyToken.(string)
				if !ok || !sharedResultASCII(key) {
					return fmt.Errorf("shared result schema keys must be ASCII")
				}
				if _, exists := fields[key]; exists {
					return fmt.Errorf("duplicate shared result key")
				}
				var child bytes.Buffer
				if err := canonicalSharedResultValue(d, &child, depth+1); err != nil {
					return err
				}
				fields[key] = child.Bytes()
			}
			if end, err := d.Token(); err != nil || end != json.Delim('}') {
				return fmt.Errorf("invalid shared result object")
			}
			keys := make([]string, 0, len(fields))
			for key := range fields {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			out.WriteByte('{')
			for i, key := range keys {
				if i > 0 {
					out.WriteByte(',')
				}
				writeSharedResultString(out, key)
				out.WriteByte(':')
				out.Write(fields[key])
			}
			out.WriteByte('}')
		case '[':
			out.WriteByte('[')
			for i := 0; d.More(); i++ {
				if i > 0 {
					out.WriteByte(',')
				}
				if err := canonicalSharedResultValue(d, out, depth+1); err != nil {
					return err
				}
			}
			if end, err := d.Token(); err != nil || end != json.Delim(']') {
				return fmt.Errorf("invalid shared result array")
			}
			out.WriteByte(']')
		default:
			return fmt.Errorf("invalid shared result delimiter")
		}
	case string:
		writeSharedResultString(out, v)
	case json.Number:
		// No floating point, even when its mathematical value is integral.
		if strings.ContainsAny(string(v), ".eE") {
			return fmt.Errorf("shared result JSON floats are forbidden")
		}
		n, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil {
			return fmt.Errorf("shared result JSON integer outside int64")
		}
		out.WriteString(strconv.FormatInt(n, 10))
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case nil:
		out.WriteString("null")
	default:
		return fmt.Errorf("invalid shared result JSON value")
	}
	return nil
}

func sharedResultASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}

// encoding/json substitutes U+FFFD for lone surrogates. Reject them before it
// can erase the distinction between the bytes previewed and the bytes approved.
func sharedResultUnicode(raw []byte) error {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		for i++; i < len(raw) && raw[i] != '"'; i++ {
			if raw[i] != '\\' {
				continue
			}
			i++
			if i >= len(raw) || raw[i] != 'u' {
				continue
			}
			if i+4 >= len(raw) {
				return fmt.Errorf("invalid Unicode escape")
			}
			n, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
			if err != nil {
				return fmt.Errorf("invalid Unicode escape")
			}
			i += 4
			if n >= 0xDC00 && n <= 0xDFFF {
				return fmt.Errorf("lone low surrogate")
			}
			if n < 0xD800 || n > 0xDBFF {
				continue
			}
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return fmt.Errorf("lone high surrogate")
			}
			low, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if err != nil || low < 0xDC00 || low > 0xDFFF {
				return fmt.Errorf("invalid surrogate pair")
			}
			i += 6
		}
	}
	return nil
}

// Unlike json.Marshal this matches ensure_ascii=false for U+2028/U+2029 and
// HTML characters as well. Strings are never normalized.
func writeSharedResultString(out *bytes.Buffer, s string) {
	const hexChars = "0123456789abcdef"
	out.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if r < 32 {
				out.WriteString(`\u00`)
				out.WriteByte(hexChars[r>>4])
				out.WriteByte(hexChars[r&15])
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
}
