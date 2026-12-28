// Package safe provides terminal, wire, and error-text sanitization helpers.
package safe

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// IsInvisibleFormatRune reports Unicode runes that can hide or reorder text: format
// characters (BiDi controls, zero-width runes, soft hyphen, tags), default-ignorable
// code points (such as Hangul fillers), and variation selectors.
func IsInvisibleFormatRune(r rune) bool {
	if r < 0x80 {
		return false
	}
	return unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// IsDisplayControlRune reports DEL, C0/C1 controls, BiDi controls, zero-width format
// runes, and Unicode line/paragraph separators that must never reach a terminal raw.
func IsDisplayControlRune(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
		IsInvisibleFormatRune(r) ||
		r == 0x2028 || r == 0x2029
}

// HasInvalidInput reports invalid UTF-8, control characters, or BiDi/invisible format runes.
func HasInvalidInput(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) || IsInvisibleFormatRune(r) {
			return true
		}
	}
	return false
}

// IsEffectivelyEmpty reports whether s has no visible content after folding whitespace,
// controls, and invisible format runes.
func IsEffectivelyEmpty(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || IsInvisibleFormatRune(r) {
			continue
		}
		return false
	}
	return true
}

// SanitizeText removes ANSI escape sequences, controls, C1, BiDi, and line separators.
// Tabs and newlines are folded to single spaces for single-line human output.
func SanitizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b {
			if i+1 < len(runes) {
				next := runes[i+1]
				if next == '[' {
					i += 2
					for i < len(runes) && (runes[i] < 0x40 || runes[i] > 0x7e) {
						i++
					}
					continue
				}
				if next == ']' {
					i += 2
					for i < len(runes) {
						if runes[i] == 0x07 {
							break
						}
						if runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\' {
							i++
							break
						}
						i++
					}
					continue
				}
				i++
			}
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
			}
			continue
		}
		if IsInvisibleFormatRune(r) || r == 0x2028 || r == 0x2029 {
			continue
		}
		if r == utf8.RuneError {
			if _, size := utf8.DecodeRuneInString(string(r)); size == 0 {
				continue
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

// NeedsWireEscape reports non-ASCII display-control runes (and DEL) that JSON encoders
// emit raw. Lower ASCII controls are already escaped by the encoder.
func NeedsWireEscape(r rune) bool {
	return r != utf8.RuneError && r >= 0x7f && IsDisplayControlRune(r)
}

// JSONEscapeRune returns the \uXXXX escape for r, using a surrogate pair above U+FFFF.
func JSONEscapeRune(r rune) string {
	if r > 0xffff {
		hi, lo := utf16.EncodeRune(r)
		return fmt.Sprintf("\\u%04x\\u%04x", hi, lo)
	}
	return fmt.Sprintf("\\u%04x", r)
}

// WireEscapeJSON escapes display-control runes that JSON allows raw (DEL, C1, BiDi,
// zero-width format runes, U+2028/U+2029) as \uXXXX sequences in an already-encoded
// JSON byte stream. String bytes remain semantically identical after decoding.
func WireEscapeJSON(raw []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if NeedsWireEscape(r) {
			out.WriteString(JSONEscapeRune(r))
		} else {
			out.Write(raw[i : i+size])
		}
		i += size
	}
	return out.Bytes()
}

// redactions run in order. Filter and query patterns run to the end of the parameter because
// CQL values contain spaces and quotes.
var redactions = []struct {
	pattern *regexp.Regexp
	replace string
}{
	{regexp.MustCompile(`(?i)\b(authorization|cookie|set-cookie)([ \t]*[:=][ \t]*).+`), "$1$2[REDACTED]"},
	{regexp.MustCompile(`(?i)(bearer|basic)([ \t]+)([^\s"',;<>]+)`), "$1$2[REDACTED]"},
	{regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.\-]*(?:://|%3a%2f%2f)(?:'[^']*'|[^\s"<>'])+`), "[REDACTED_URL]"},
	{regexp.MustCompile(`(^|[\s("'=])//[A-Za-z0-9.\-]+(?:[:/?](?:'[^']*'|[^\s"<>'])*)?`), "$1[REDACTED_URL]"},
	{regexp.MustCompile(`(?i)\b(cql_filter|filter|bbox)([ \t]*(?:=|%3d)[ \t]*)[^&]+`), "$1$2[REDACTED]"},
	{regexp.MustCompile(`(?i)\b(bbox)[ \t]*\([^)]*\)?`), "$1([REDACTED])"},
	{regexp.MustCompile(`\?[^\s"<>'=]+=(?:'[^']*'|[^\s"<>'])*`), "?[REDACTED_QUERY]"},
	{regexp.MustCompile(`[^\s:/@"'<>]+:[^/\s@]+@`), "[REDACTED]@"},
	{regexp.MustCompile(`(?i)\b(password|passwd|secret|token|api[_\-]?key|access_token|session|signature)([ \t]*(?:[:=]|%3d)[ \t]*)([^\s"',;&]+)`), "$1$2[REDACTED]"},
}

// Redact strips BiDi, control, and invisible runes first, so they cannot split a marker, and
// then removes URLs, query strings, WFS filters, bounding boxes, credentials, and tokens.
func Redact(s string) string {
	out := SanitizeText(s)
	for _, r := range redactions {
		out = r.pattern.ReplaceAllString(out, r.replace)
	}
	return out
}

// BoundRedacted redacts s and truncates it to at most max bytes (rune-safe).
func BoundRedacted(s string, max int) string {
	red := Redact(s)
	if max <= 0 || len(red) <= max {
		return red
	}
	suffix := "..."
	if max <= len(suffix) {
		suffix = ""
	}
	cut := max - len(suffix)
	for cut > 0 && !utf8.RuneStart(red[cut]) {
		cut--
	}
	return red[:cut] + suffix
}

// QuoteInput quotes user input for a diagnostic. It redacts before quoting, because
// quoting first would turn hidden runes into visible escapes that split a secret marker.
func QuoteInput(s string) string {
	return fmt.Sprintf("%q", Redact(s))
}
