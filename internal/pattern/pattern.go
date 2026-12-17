// Package pattern implements simple patterns, the matching rules used by
// Netdata configuration files and adopted throughout Vitals: a list of
// space-separated words where "*" matches any run of characters (including
// "/"), a leading "!" makes a word negative, and the first word that matches
// decides the result. A string that no word matches does not match.
package pattern

import "strings"

// Match reports whether s matches the space-separated pattern list.
func Match(list, s string) bool {
	m, _ := MatchSep(list, s, " \t\n")
	return m
}

// MatchSep is Match with custom word separators. decided reports whether a
// word matched at all (positively or negatively).
func MatchSep(list, s, seps string) (matched, decided bool) {
	for _, w := range strings.FieldsFunc(list, func(r rune) bool { return strings.ContainsRune(seps, r) }) {
		neg := strings.HasPrefix(w, "!")
		if neg {
			w = w[1:]
		}
		if Glob(w, s) {
			return !neg, true
		}
	}
	return false, false
}

// Glob matches s against a single word in which "*" matches any run of
// characters. No other character is special.
func Glob(p, s string) bool {
	if !strings.Contains(p, "*") {
		return p == s
	}
	parts := strings.Split(p, "*")
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return strings.HasSuffix(s, last)
}

// Labels is a parsed label filter such as "device=!wl* * mount_point=/data*":
// each key must be present and its value must match the words that follow it.
type Labels []LabelRule

// LabelRule is one key and the pattern its value must match.
type LabelRule struct {
	Key     string
	Pattern string
}

// ParseLabels parses "key=pattern [pattern...] key2=pattern ..." where a word
// without "=" continues the pattern of the previous key.
func ParseLabels(s string) Labels {
	var out Labels
	for _, w := range strings.Fields(s) {
		neg := strings.HasPrefix(w, "!")
		body := strings.TrimPrefix(w, "!")
		if k, v, ok := strings.Cut(body, "="); ok && k != "" {
			if neg {
				v = "!" + v
			}
			out = append(out, LabelRule{Key: k, Pattern: v})
			continue
		}
		if len(out) > 0 {
			out[len(out)-1].Pattern += " " + w
		}
	}
	// merge repeated keys, keeping order of their words
	merged := Labels{}
	idx := map[string]int{}
	for _, r := range out {
		if i, ok := idx[r.Key]; ok {
			merged[i].Pattern += " " + r.Pattern
			continue
		}
		idx[r.Key] = len(merged)
		merged = append(merged, r)
	}
	return merged
}

// Match reports whether every rule's key is present in labels with a matching value.
func (ls Labels) Match(labels map[string]string) bool {
	for _, r := range ls {
		v, ok := labels[r.Key]
		if !ok || !Match(r.Pattern, v) {
			return false
		}
	}
	return true
}

// String renders the filter back to its text form.
func (ls Labels) String() string {
	var b strings.Builder
	for i, r := range ls {
		if i > 0 {
			b.WriteByte(' ')
		}
		ws := strings.Fields(r.Pattern)
		for j, w := range ws {
			if j > 0 {
				b.WriteByte(' ')
			}
			if j == 0 {
				b.WriteString(r.Key + "=")
			}
			b.WriteString(w)
		}
	}
	return b.String()
}
