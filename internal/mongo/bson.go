// Package mongo is a minimal MongoDB client: enough to authenticate (SCRAM)
// and insert documents, which is what the MongoDB exporter needs.
package mongo

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"
)

// D is an ordered BSON document. MongoDB reads a command's name from the
// first key, so commands are always D, never maps.
type D []E

// E is one element of a D.
type E struct {
	Key   string
	Value any
}

// Binary is BSON binary data with a subtype.
type Binary struct {
	Subtype byte
	Data    []byte
}

// Marshal encodes a document. Values may be D, map[string]any, []any,
// []D, string, bool, int, int32, int64, float64, time.Time, Binary, []byte
// or nil.
func Marshal(doc any) ([]byte, error) {
	return appendDoc(nil, doc)
}

func appendDoc(b []byte, doc any) ([]byte, error) {
	start := len(b)
	b = append(b, 0, 0, 0, 0)
	var err error
	switch d := doc.(type) {
	case D:
		for _, e := range d {
			if b, err = appendElem(b, e.Key, e.Value); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k, v := range d {
			if b, err = appendElem(b, k, v); err != nil {
				return nil, err
			}
		}
	case map[string]string:
		for k, v := range d {
			b, _ = appendElem(b, k, v)
		}
	default:
		return nil, fmt.Errorf("bson: cannot encode %T as a document", doc)
	}
	b = append(b, 0)
	binary.LittleEndian.PutUint32(b[start:], uint32(len(b)-start))
	return b, nil
}

func appendArray(b []byte, n int, at func(i int) any) ([]byte, error) {
	start := len(b)
	b = append(b, 0, 0, 0, 0)
	var err error
	for i := 0; i < n; i++ {
		if b, err = appendElem(b, fmt.Sprint(i), at(i)); err != nil {
			return nil, err
		}
	}
	b = append(b, 0)
	binary.LittleEndian.PutUint32(b[start:], uint32(len(b)-start))
	return b, nil
}

func cstring(b []byte, s string) []byte {
	return append(append(b, s...), 0)
}

func appendElem(b []byte, k string, v any) ([]byte, error) {
	switch x := v.(type) {
	case nil:
		return cstring(append(b, 0x0A), k), nil
	case float64:
		b = cstring(append(b, 0x01), k)
		return binary.LittleEndian.AppendUint64(b, math.Float64bits(x)), nil
	case string:
		b = cstring(append(b, 0x02), k)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(x)+1))
		return cstring(b, x), nil
	case D, map[string]any, map[string]string:
		return appendDoc(cstring(append(b, 0x03), k), x)
	case []any:
		return appendArray(cstring(append(b, 0x04), k), len(x), func(i int) any { return x[i] })
	case []D:
		return appendArray(cstring(append(b, 0x04), k), len(x), func(i int) any { return x[i] })
	case []string:
		return appendArray(cstring(append(b, 0x04), k), len(x), func(i int) any { return x[i] })
	case Binary:
		b = cstring(append(b, 0x05), k)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(x.Data)))
		return append(append(b, x.Subtype), x.Data...), nil
	case []byte:
		return appendElem(b, k, Binary{Data: x})
	case bool:
		b = cstring(append(b, 0x08), k)
		if x {
			return append(b, 1), nil
		}
		return append(b, 0), nil
	case time.Time:
		b = cstring(append(b, 0x09), k)
		return binary.LittleEndian.AppendUint64(b, uint64(x.UnixMilli())), nil
	case int32:
		b = cstring(append(b, 0x10), k)
		return binary.LittleEndian.AppendUint32(b, uint32(x)), nil
	case int64:
		b = cstring(append(b, 0x12), k)
		return binary.LittleEndian.AppendUint64(b, uint64(x)), nil
	case int:
		return appendElem(b, k, int64(x))
	}
	return nil, fmt.Errorf("bson: cannot encode %T", v)
}

// Unmarshal decodes a document into a map; arrays become []any, nested
// documents map[string]any, binary Binary, datetimes time.Time and
// ObjectIds their 12 bytes as a string of hex.
func Unmarshal(b []byte) (map[string]any, error) {
	m, _, err := readDoc(b)
	return m, err
}

func readDoc(b []byte) (map[string]any, int, error) {
	if len(b) < 5 {
		return nil, 0, fmt.Errorf("bson: short document")
	}
	n := int(binary.LittleEndian.Uint32(b))
	if n < 5 || n > len(b) || b[n-1] != 0 {
		return nil, 0, fmt.Errorf("bson: bad document length %d", n)
	}
	out := map[string]any{}
	p := 4
	for p < n-1 {
		t := b[p]
		p++
		end := p
		for end < n && b[end] != 0 {
			end++
		}
		if end >= n {
			return nil, 0, fmt.Errorf("bson: unterminated key")
		}
		key := string(b[p:end])
		p = end + 1
		v, used, err := readValue(t, b[p:n])
		if err != nil {
			return nil, 0, fmt.Errorf("bson: %s: %v", key, err)
		}
		out[key] = v
		p += used
	}
	return out, n, nil
}

func need(b []byte, n int) error {
	if len(b) < n {
		return fmt.Errorf("truncated value")
	}
	return nil
}

func readValue(t byte, b []byte) (any, int, error) {
	switch t {
	case 0x01:
		if err := need(b, 8); err != nil {
			return nil, 0, err
		}
		return math.Float64frombits(binary.LittleEndian.Uint64(b)), 8, nil
	case 0x02, 0x0D, 0x0E: // string, javascript, symbol
		if err := need(b, 4); err != nil {
			return nil, 0, err
		}
		l := int(binary.LittleEndian.Uint32(b))
		if l < 1 || 4+l > len(b) {
			return nil, 0, fmt.Errorf("bad string length")
		}
		return string(b[4 : 4+l-1]), 4 + l, nil
	case 0x03:
		m, n, err := readDoc(b)
		return m, n, err
	case 0x04:
		m, n, err := readDoc(b)
		if err != nil {
			return nil, 0, err
		}
		arr := make([]any, len(m))
		for i := range arr {
			arr[i] = m[fmt.Sprint(i)]
		}
		return arr, n, nil
	case 0x05:
		if err := need(b, 5); err != nil {
			return nil, 0, err
		}
		l := int(binary.LittleEndian.Uint32(b))
		if 5+l > len(b) {
			return nil, 0, fmt.Errorf("bad binary length")
		}
		return Binary{Subtype: b[4], Data: append([]byte(nil), b[5:5+l]...)}, 5 + l, nil
	case 0x06, 0x0A, 0x7F, 0xFF: // undefined, null, max key, min key
		return nil, 0, nil
	case 0x07:
		if err := need(b, 12); err != nil {
			return nil, 0, err
		}
		return fmt.Sprintf("%x", b[:12]), 12, nil
	case 0x08:
		if err := need(b, 1); err != nil {
			return nil, 0, err
		}
		return b[0] != 0, 1, nil
	case 0x09:
		if err := need(b, 8); err != nil {
			return nil, 0, err
		}
		return time.UnixMilli(int64(binary.LittleEndian.Uint64(b))), 8, nil
	case 0x0B: // regex: two cstrings
		i := 0
		for k := 0; k < 2; k++ {
			for i < len(b) && b[i] != 0 {
				i++
			}
			i++
		}
		if i > len(b) {
			return nil, 0, fmt.Errorf("bad regex")
		}
		return nil, i, nil
	case 0x10:
		if err := need(b, 4); err != nil {
			return nil, 0, err
		}
		return int32(binary.LittleEndian.Uint32(b)), 4, nil
	case 0x11, 0x12:
		if err := need(b, 8); err != nil {
			return nil, 0, err
		}
		return int64(binary.LittleEndian.Uint64(b)), 8, nil
	case 0x13:
		if err := need(b, 16); err != nil {
			return nil, 0, err
		}
		return nil, 16, nil
	}
	return nil, 0, fmt.Errorf("unsupported BSON type 0x%02x", t)
}

// num reads a BSON number of any width as a float64.
func num(v any) float64 {
	switch x := v.(type) {
	case int32:
		return float64(x)
	case int64:
		return float64(x)
	case float64:
		return x
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// Doc builds a D from alternating keys and values.
func Doc(kv ...any) D {
	d := make(D, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		d = append(d, E{Key: fmt.Sprint(kv[i]), Value: kv[i+1]})
	}
	return d
}
