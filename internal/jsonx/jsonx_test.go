package jsonx

import (
	"context"
	"strings"
	"testing"
)

func TestValidateAcceptsValidJSON(t *testing.T) {
	cases := []string{
		`{"a":1}`,
		`[{"id":"1"},{"id":"2"}]`,
		`{"totales":"4307","items":[true,false,null,"x",1.5e2]}`,
		`{"emoji":"\ud83d\ude00"}`,
	}
	for _, c := range cases {
		if err := Validate(context.Background(), []byte(c), Options{}); err != nil {
			t.Fatalf("Validate(%s) unexpected error: %v", c, err)
		}
	}
}

func TestValidateRejectsUnsafeJSON(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		opts Options
	}{
		{"duplicate key", `{"a":1,"a":2}`, Options{}},
		{"nested duplicate", `{"x":{"a":1,"a":2}}`, Options{}},
		{"case variant reserved", `{"Tomo":"1"}`, Options{ReservedKeys: []string{"tomo"}}},
		{"case variant duplicate", `{"a":1,"A":2}`, Options{CaseInsensitiveKeys: true}},
		{"unicode-fold reserved", `{"totales":"3","totale\u017f":"0"}`, Options{ReservedKeys: []string{"totales"}}},
		{"unicode-fold duplicate", `{"k":1,"\u212a":2}`, Options{CaseInsensitiveKeys: true}},
		{"unicode-fold top-level rejected", `{"re\u017fult":{}}`, Options{RejectTopLevelKeys: []string{"result"}}},
		{"unpaired high surrogate", `{"a":"\ud800"}`, Options{}},
		{"unpaired low surrogate", `{"a":"\udc00"}`, Options{}},
		{"high + non-low", `{"a":"\ud800\u0041"}`, Options{}},
		{"depth exceeded", strings.Repeat(`{"a":`, 5) + `1` + strings.Repeat(`}`, 5), Options{MaxDepth: 4}},
		{"token cap", `[1,2,3,4,5,6,7,8,9,10]`, Options{MaxTokens: 5}},
		{"key cap", `{"a":1,"b":2,"c":3}`, Options{MaxKeys: 2}},
		{"top-level rejected", `{"method":"x","result":{}}`, Options{RejectTopLevelKeys: []string{"result", "error"}}},
		{"top-level case variant rejected", `{"Result":{}}`, Options{RejectTopLevelKeys: []string{"result"}}},
		{"malformed", `{"a":}`, Options{}},
		{"trailing", `{"a":1} {"b":2}`, Options{}},
		{"control in string", "{\"a\":\"x\x01\"}", Options{}},
		{"number too long", `{"a":1234567890123456789012345678901234567890}`, Options{MaxNumberBytes: 8}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Validate(context.Background(), []byte(tt.raw), tt.opts); err == nil {
				t.Fatalf("Validate(%s) expected error", tt.raw)
			}
		})
	}
}

func TestDepthRootInclusive(t *testing.T) {
	// Root object is depth 1; 64 nested containers allowed, 65 rejected.
	ok := strings.Repeat(`{"a":`, 64) + `1` + strings.Repeat(`}`, 64)
	if err := Validate(context.Background(), []byte(ok), Options{MaxDepth: 64}); err != nil {
		t.Fatalf("depth 64 rejected: %v", err)
	}
	bad := strings.Repeat(`{"a":`, 65) + `1` + strings.Repeat(`}`, 65)
	if err := Validate(context.Background(), []byte(bad), Options{MaxDepth: 64}); err == nil {
		t.Fatal("depth 65 accepted")
	}
}

func TestParseExactJSONInt64(t *testing.T) {
	for raw, want := range map[string]int64{"0": 0, " -7 ": -7, "9223372036854775807": 9223372036854775807} {
		if got, err := ParseExactJSONInt64([]byte(raw)); err != nil || got != want {
			t.Errorf("ParseExactJSONInt64(%q) = %d, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "-", "01", "1.0", "1e3", `"1"`, "null", "9223372036854775808"} {
		if _, err := ParseExactJSONInt64([]byte(raw)); err == nil {
			t.Errorf("ParseExactJSONInt64(%q) accepted", raw)
		}
	}
}
