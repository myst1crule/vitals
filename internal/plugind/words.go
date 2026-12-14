package plugind

import (
	"math"
	"strconv"
	"strings"
)

// splitParams splits one protocol line into parameters, following the
// external plugin protocol: parameters are separated by spaces or tabs; a
// parameter that starts with a single or double quote runs to the next
// matching quote; inside quotes a backslash makes the next character literal
// (the backslash itself is kept).
func splitParams(s string) []string {
	var out []string
	i, n := 0, len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= n {
			break
		}
		if q := s[i]; q == '"' || q == '\'' {
			i++
			start := i
			for i < n && s[i] != q {
				if s[i] == '\\' && i+1 < n {
					i++
				}
				i++
			}
			out = append(out, s[start:min(i, n)])
			i++ // closing quote
			continue
		}
		start := i
		for i < n && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' {
			i++
		}
		out = append(out, s[start:i])
	}
	return out
}

func param(w []string, i int) string {
	if i < len(w) {
		return w[i]
	}
	return ""
}

// emptyName reports the values the protocol uses for "no name".
func emptyName(s string) bool {
	return s == "" || s == "null" || s == "(null)"
}

// cleanText converts backslashes the way the protocol defines for names and titles.
func cleanText(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\\", "/")
}

// cleanLabelName maps a label name to the allowed character set.
func cleanLabelName(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-', c == '.', c == '/':
		case c == ',':
			b[i] = '.'
		case c == '\\':
			b[i] = '/'
		case c >= 0x80:
			b[i] = '_'
		default:
			b[i] = '_'
		}
	}
	return string(b)
}

// cleanLabelValue maps a label value to the allowed character set.
func cleanLabelValue(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch c {
		case ';', '=':
			b[i] = ':'
		case ',':
			b[i] = '.'
		case '\\':
			b[i] = '/'
		default:
			if c < 0x20 || c == 0x7f {
				b[i] = '_'
			}
		}
	}
	return string(b)
}

// parseIntValue parses a collected value of an integer dimension: decimal,
// or hexadecimal with a 0x prefix. Decimal fractions are accepted too, for
// plugins that are lax about the integer rule.
func parseIntValue(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		u, err := strconv.ParseUint(s[2:], 16, 64)
		if err != nil {
			return 0, false
		}
		return float64(int64(u)), true
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return float64(v), true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// parseFloatValue parses a collected value of a type=float dimension:
// decimal, or "@" followed by the IEEE 754 bits in unpadded base64.
func parseFloatValue(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	if s[0] == '@' {
		return decodeFloatBits(s[1:])
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return parseIntValue(s)
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// decodeFloatBits decodes the base64 form of a float64's bits: digits
// A-Z a-z 0-9 + /, most significant first, without padding.
func decodeFloatBits(s string) (float64, bool) {
	if s == "" || len(s) > 11 {
		return 0, false
	}
	var u uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		var d uint64
		switch {
		case c >= 'A' && c <= 'Z':
			d = uint64(c - 'A')
		case c >= 'a' && c <= 'z':
			d = uint64(c-'a') + 26
		case c >= '0' && c <= '9':
			d = uint64(c-'0') + 52
		case c == '+':
			d = 62
		case c == '/':
			d = 63
		default:
			return 0, false
		}
		u = u<<6 | d
	}
	return math.Float64frombits(u), true
}

// encodeFloatBits is the inverse of decodeFloatBits (used by tests).
func encodeFloatBits(v float64) string {
	u := math.Float64bits(v)
	const digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	if u == 0 {
		return "A"
	}
	var b []byte
	for u > 0 {
		b = append(b, digits[u&63])
		u >>= 6
	}
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return string(b)
}
