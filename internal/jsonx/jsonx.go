// Package jsonx provides single-pass, allocation-bounded JSON validation helpers.
package jsonx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Options configures Validate. Zero values select conservative defaults.
type Options struct {
	MaxBytes             int
	MaxDepth             int
	MaxTokens            int
	MaxKeys              int
	MaxTotalMembers      int
	MaxKeyBytes          int
	MaxAggregateKeyBytes int
	MaxNumberBytes       int
	CaseInsensitiveKeys  bool
	ReservedKeys         []string
	RejectTopLevelKeys   []string
	RejectCaseVariants   bool
}

// ValidationError describes a single-pass JSON safety failure without echoing raw keys.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func optInt(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// FoldKey folds a key the way encoding/json matches struct fields: every rune maps to the
// smallest member of its simple-folding orbit, so U+017F folds with "s" and U+212A with "k".
func FoldKey(key string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, key)
}

type frame struct {
	kind     byte // '{' or '['
	state    byte // 0 start, 1 colon, 2 value, 3 comma/close
	seen     map[string]struct{}
	seenFold map[string]struct{}
}

// Validate performs a single-pass JSON syntax and safety validation without allocating
// maps for values. It rejects invalid UTF-8, malformed syntax, unpaired UTF-16 surrogate
// escapes, duplicate keys, case-variant reserved keys, forbidden top-level keys, and
// violates configured depth/token/key/byte caps.
func Validate(ctx context.Context, raw []byte, opts Options) error {
	if opts.MaxBytes > 0 && len(raw) > opts.MaxBytes {
		return &ValidationError{Message: fmt.Sprintf("JSON payload exceeds %d-byte limit", opts.MaxBytes)}
	}
	if len(raw) == 0 {
		return &ValidationError{Message: "empty JSON payload"}
	}
	if !utf8.Valid(raw) {
		return &ValidationError{Message: "invalid UTF-8 in JSON payload"}
	}
	maxDepth := optInt(opts.MaxDepth, 64)
	maxTokens := optInt(opts.MaxTokens, 1<<20)
	maxKeys := optInt(opts.MaxKeys, 512)
	maxMembers := optInt(opts.MaxTotalMembers, 1<<20)
	maxKeyBytes := optInt(opts.MaxKeyBytes, 1024)
	maxAggregateKeyBytes := optInt(opts.MaxAggregateKeyBytes, 4<<20)
	maxNumberBytes := optInt(opts.MaxNumberBytes, 128)

	reserved := make(map[string]string, len(opts.ReservedKeys))
	for _, k := range opts.ReservedKeys {
		reserved[FoldKey(k)] = k
	}
	rejected := make(map[string]struct{}, len(opts.RejectTopLevelKeys))
	for _, k := range opts.RejectTopLevelKeys {
		rejected[FoldKey(k)] = struct{}{}
	}

	var stack []frame
	i, n := 0, len(raw)
	totalTokens, totalMembers, totalKeyBytes := 0, 0, 0
	sawRoot := false

	skipWS := func() {
		for i < n && isWS(raw[i]) {
			i++
		}
	}
	bumpToken := func() error {
		totalTokens++
		if totalTokens > maxTokens {
			return &ValidationError{Message: "JSON token safety limit exceeded"}
		}
		if ctx != nil && totalTokens&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return nil
	}
	bumpMember := func() error {
		totalMembers++
		if totalMembers > maxMembers {
			return &ValidationError{Message: "JSON member/element safety limit exceeded"}
		}
		return nil
	}
	finishValue := func() {
		if len(stack) == 0 {
			sawRoot = true
			return
		}
		stack[len(stack)-1].state = 3
	}

	for {
		skipWS()
		if len(stack) == 0 {
			if sawRoot {
				if i < n {
					return &ValidationError{Message: "unexpected trailing JSON tokens"}
				}
				return nil
			}
			if i >= n {
				return &ValidationError{Message: "truncated JSON payload"}
			}
		} else {
			if i >= n {
				return &ValidationError{Message: "truncated JSON payload"}
			}
			top := &stack[len(stack)-1]
			if top.kind == '{' {
				switch top.state {
				case 0:
					if raw[i] == '}' {
						if err := bumpToken(); err != nil {
							return err
						}
						i++
						stack = stack[:len(stack)-1]
						finishValue()
						continue
					}
					if raw[i] != '"' {
						return &ValidationError{Message: "expected string object key"}
					}
					if err := bumpToken(); err != nil {
						return err
					}
					end, hasEsc, err := scanString(raw, i)
					if err != nil {
						return err
					}
					rawKeyLen := end - i - 2
					if rawKeyLen > maxKeyBytes {
						return &ValidationError{Message: "JSON object key exceeded length limit"}
					}
					totalKeyBytes += rawKeyLen
					if totalKeyBytes > maxAggregateKeyBytes {
						return &ValidationError{Message: "JSON aggregate key bytes exceeded"}
					}
					var key string
					if !hasEsc {
						key = string(raw[i+1 : end-1])
					} else if err := json.Unmarshal(raw[i:end], &key); err != nil {
						return &ValidationError{Message: "malformed JSON string key"}
					}
					if _, dup := top.seen[key]; dup {
						return &ValidationError{Message: "duplicate JSON object key"}
					}
					lower := FoldKey(key)
					if opts.CaseInsensitiveKeys {
						if _, dup := top.seenFold[lower]; dup {
							return &ValidationError{Message: "case-variant duplicate JSON object key"}
						}
						top.seenFold[lower] = struct{}{}
					}
					if canonical, ok := reserved[lower]; ok && key != canonical {
						return &ValidationError{Message: "case-variant reserved JSON key"}
					}
					if len(stack) == 1 {
						if _, bad := rejected[lower]; bad {
							return &ValidationError{Message: "reserved response field is not allowed in request frame"}
						}
					}
					if len(top.seen) >= maxKeys {
						return &ValidationError{Message: "JSON object key limit exceeded"}
					}
					if err := bumpMember(); err != nil {
						return err
					}
					top.seen[key] = struct{}{}
					top.state = 1
					i = end
					continue
				case 1:
					if raw[i] != ':' {
						return &ValidationError{Message: "malformed JSON syntax"}
					}
					i++
					top.state = 2
					continue
				case 3:
					if raw[i] == '}' {
						if err := bumpToken(); err != nil {
							return err
						}
						i++
						stack = stack[:len(stack)-1]
						finishValue()
						continue
					}
					if raw[i] != ',' {
						return &ValidationError{Message: "malformed JSON syntax"}
					}
					i++
					skipWS()
					if i >= n || raw[i] != '"' {
						return &ValidationError{Message: "expected string object key"}
					}
					top.state = 0
					continue
				}
			} else {
				switch top.state {
				case 0:
					if raw[i] == ']' {
						if err := bumpToken(); err != nil {
							return err
						}
						i++
						stack = stack[:len(stack)-1]
						finishValue()
						continue
					}
					if err := bumpMember(); err != nil {
						return err
					}
				case 3:
					if raw[i] == ']' {
						if err := bumpToken(); err != nil {
							return err
						}
						i++
						stack = stack[:len(stack)-1]
						finishValue()
						continue
					}
					if raw[i] != ',' {
						return &ValidationError{Message: "malformed JSON syntax"}
					}
					i++
					skipWS()
					if i >= n || raw[i] == ']' {
						return &ValidationError{Message: "malformed JSON syntax"}
					}
					if err := bumpMember(); err != nil {
						return err
					}
				}
			}
		}

		if err := bumpToken(); err != nil {
			return err
		}
		switch raw[i] {
		case '{':
			if len(stack) >= maxDepth {
				return &ValidationError{Message: "JSON nesting depth exceeded"}
			}
			stack = append(stack, frame{kind: '{', state: 0, seen: make(map[string]struct{}), seenFold: make(map[string]struct{})})
			i++
		case '[':
			if len(stack) >= maxDepth {
				return &ValidationError{Message: "JSON nesting depth exceeded"}
			}
			stack = append(stack, frame{kind: '[', state: 0})
			i++
		case '"':
			end, _, err := scanString(raw, i)
			if err != nil {
				return err
			}
			i = end
			finishValue()
		case 't':
			if i+4 > n || string(raw[i:i+4]) != "true" {
				return &ValidationError{Message: "malformed JSON syntax"}
			}
			i += 4
			finishValue()
		case 'f':
			if i+5 > n || string(raw[i:i+5]) != "false" {
				return &ValidationError{Message: "malformed JSON syntax"}
			}
			i += 5
			finishValue()
		case 'n':
			if i+4 > n || string(raw[i:i+4]) != "null" {
				return &ValidationError{Message: "malformed JSON syntax"}
			}
			i += 4
			finishValue()
		default:
			if raw[i] == '-' || (raw[i] >= '0' && raw[i] <= '9') {
				end, err := scanNumber(raw, i)
				if err != nil {
					return &ValidationError{Message: "malformed JSON syntax"}
				}
				if end-i > maxNumberBytes {
					return &ValidationError{Message: "JSON number token exceeded length limit"}
				}
				i = end
				finishValue()
			} else {
				return &ValidationError{Message: "malformed JSON syntax"}
			}
		}
	}
}

func scanString(raw []byte, start int) (end int, hasEsc bool, err error) {
	n := len(raw)
	if start >= n || raw[start] != '"' {
		return 0, false, &ValidationError{Message: "malformed JSON syntax"}
	}
	for i := start + 1; i < n; i++ {
		c := raw[i]
		if c == '"' {
			return i + 1, hasEsc, nil
		}
		if c < 0x20 {
			return 0, false, &ValidationError{Message: "unescaped control character in JSON string"}
		}
		if c != '\\' {
			continue
		}
		hasEsc = true
		i++
		if i >= n {
			return 0, false, &ValidationError{Message: "malformed JSON string escape"}
		}
		switch raw[i] {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			if i+5 > n {
				return 0, false, &ValidationError{Message: "malformed JSON unicode escape"}
			}
			u1, ok := parseHex4(raw[i+1 : i+5])
			if !ok {
				return 0, false, &ValidationError{Message: "malformed JSON unicode escape"}
			}
			if u1 >= 0xD800 && u1 <= 0xDBFF {
				if i+11 > n || raw[i+5] != '\\' || raw[i+6] != 'u' {
					return 0, false, &ValidationError{Message: "unpaired UTF-16 surrogate escape"}
				}
				u2, ok2 := parseHex4(raw[i+7 : i+11])
				if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
					return 0, false, &ValidationError{Message: "unpaired UTF-16 surrogate escape"}
				}
				i += 10
			} else if u1 >= 0xDC00 && u1 <= 0xDFFF {
				return 0, false, &ValidationError{Message: "unpaired UTF-16 surrogate escape"}
			} else {
				i += 4
			}
		default:
			return 0, false, &ValidationError{Message: "malformed JSON string escape"}
		}
	}
	return 0, false, &ValidationError{Message: "unterminated JSON string"}
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var v uint16
	for i := 0; i < 4; i++ {
		c := b[i]
		var d uint16
		switch {
		case c >= '0' && c <= '9':
			d = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint16(c-'A') + 10
		default:
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}

func scanNumber(raw []byte, start int) (int, error) {
	n := len(raw)
	i := start
	if i < n && raw[i] == '-' {
		i++
	}
	if i >= n {
		return 0, errors.New("malformed number")
	}
	if raw[i] == '0' {
		i++
	} else if raw[i] >= '1' && raw[i] <= '9' {
		i++
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	} else {
		return 0, errors.New("malformed number")
	}
	if i < n && raw[i] == '.' {
		i++
		if i >= n || raw[i] < '0' || raw[i] > '9' {
			return 0, errors.New("malformed number")
		}
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	}
	if i < n && (raw[i] == 'e' || raw[i] == 'E') {
		i++
		if i < n && (raw[i] == '+' || raw[i] == '-') {
			i++
		}
		if i >= n || raw[i] < '0' || raw[i] > '9' {
			return 0, errors.New("malformed number")
		}
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	}
	return i, nil
}

func isWS(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// TrimWS trims RFC 8259 JSON whitespace.
func TrimWS(b []byte) []byte {
	start := 0
	for start < len(b) && isWS(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isWS(b[end-1]) {
		end--
	}
	return b[start:end]
}

// IsNull reports whether trimmed raw is the JSON null literal.
func IsNull(raw []byte) bool {
	return bytes.Equal(TrimWS(raw), []byte("null"))
}

// HasUnpairedSurrogateEscape reports whether raw contains a \uD800-\uDFFF sequence
// that is not a valid high+low surrogate pair.
func HasUnpairedSurrogateEscape(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			continue
		}
		if raw[i+1] != 'u' {
			i++
			continue
		}
		if i+6 > len(raw) {
			return true
		}
		u, ok := parseHex4(raw[i+2 : i+6])
		if !ok {
			return true
		}
		if u >= 0xD800 && u <= 0xDBFF {
			if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return true
			}
			u2, ok2 := parseHex4(raw[i+8 : i+12])
			if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
				return true
			}
			i += 11
			continue
		}
		if u >= 0xDC00 && u <= 0xDFFF {
			return true
		}
		i += 5
	}
	return false
}

// ParseExactJSONInt64 accepts only an RFC 8259 integer token (no fraction/exponent,
// no leading zeros) that fits int64.
func ParseExactJSONInt64(raw []byte) (int64, error) {
	b := TrimWS(raw)
	if len(b) == 0 {
		return 0, errors.New("empty JSON integer")
	}
	i := 0
	if b[0] == '-' {
		i = 1
		if len(b) == 1 {
			return 0, errors.New("invalid JSON integer")
		}
	}
	if b[i] == '0' {
		if len(b) != i+1 {
			return 0, errors.New("invalid JSON integer")
		}
	} else if b[i] < '1' || b[i] > '9' {
		return 0, errors.New("invalid JSON integer")
	}
	for j := i + 1; j < len(b); j++ {
		if b[j] < '0' || b[j] > '9' {
			return 0, errors.New("invalid JSON integer")
		}
	}
	v, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return 0, errors.New("JSON integer out of range")
	}
	return v, nil
}
