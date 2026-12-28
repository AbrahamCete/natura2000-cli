package safe

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeTextStripsControlsAndBiDi(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"ansi color", "\x1b[31mred\x1b[0m", "red"},
		{"osc title", "\x1b]0;title\x07ok", "ok"},
		{"c1 control", "a\u0085b\u009fc", "abc"},
		{"bidi override", "abc\u202edef", "abcdef"},
		{"zero width", "a\u200bb\u200dc", "abc"},
		{"newline folded", "line1\nline2", "line1 line2"},
		{"tab folded", "a\tb", "a b"},
		{"html preserved", "<b>x</b>", "<b>x</b>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SanitizeText(tt.in); got != tt.want {
				t.Fatalf("SanitizeText(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestHasInvalidInputAndEffectiveEmpty(t *testing.T) {
	if HasInvalidInput("másca normal") {
		t.Fatal("plain UTF-8 text flagged invalid")
	}
	for _, bad := range []string{"a\x00b", "a\u202eb", "a\u200bb", "bad\xff"} {
		if !HasInvalidInput(bad) {
			t.Fatalf("expected invalid input for %q", bad)
		}
	}
	for _, s := range []string{"", "   \t", "\u200b\u200e", "\u202a \u2069"} {
		if !IsEffectivelyEmpty(s) {
			t.Fatalf("expected effectively empty for %q", s)
		}
	}
	if IsEffectivelyEmpty("marca") {
		t.Fatal("visible text treated as empty")
	}
}

func TestWireEscapeJSON(t *testing.T) {
	in := []byte(`{"t":"a` + "\u0085\u202e\u2028" + `b"}`)
	got := []byte(WireEscapeJSON(in))
	want := `{"t":"a\u0085\u202e\u2028b"}`
	if string(got) != want {
		t.Fatalf("WireEscapeJSON = %s, want %s", got, want)
	}
}

func TestRedact(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		forbidden []string
	}{
		{"bearer", "Authorization: Bearer supersecret123", []string{"supersecret123"}},
		{"bare bearer", "failed with bearer tok_abc.def", []string{"tok_abc.def"}},
		{"bidi before bearer", "Bearer\u202e\u200b s3cr3tValue", []string{"s3cr3tValue"}},
		{"url", "error fetching https://user:pass@example.com/path?token=abc", []string{"example.com", "user:pass", "token=abc"}},
		{"credentials", "dial tcp admin:hunter2@10.0.0.1:443 failed", []string{"admin:hunter2"}},
		{"cql filter", "bad cql_filter=titular ILIKE '%SECRETO%' AND x=1", []string{"SECRETO", "x=1"}},
		{"encoded cql filter", "bad cql_filter%3Dtitular%20SECRETO", []string{"SECRETO"}},
		{"bbox parameter", "bad bbox=-4.1,40.7,-3.9,40.9", []string{"40.7"}},
		{"bbox function", "bad BBOX(geom,-4.1,40.7,-3.9,40.9,'CRS:84')", []string{"40.7"}},
		{"query string", "bad /geoserver/wfs?typeNames=a:b&x=SECRETO", []string{"typeNames", "SECRETO"}},
		{"scheme-relative url", "bad //internal.example:8443/wfs", []string{"internal.example"}},
		{"encoded url", "bad https%3A%2F%2Finternal.example%2Fwfs", []string{"internal.example"}},
		{"token assign", "api_key=abcdef123456", []string{"abcdef123456"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := Redact(tt.in)
			for _, f := range tt.forbidden {
				if strings.Contains(out, f) {
					t.Fatalf("Redact(%q) = %q still contains %q", tt.in, out, f)
				}
			}
		})
	}
}

func TestInvisibleRunesAreEffectivelyEmpty(t *testing.T) {
	for _, r := range []rune{0x2060, 0x00ad, 0x3164, 0x115f, 0x034f, 0xfe0f, 0xe0001} {
		if !IsEffectivelyEmpty(string(r)) || !HasInvalidInput("a"+string(r)) {
			t.Errorf("U+%04X not treated as invisible", r)
		}
	}
}

func TestWireEscapeJSONSupplementaryRune(t *testing.T) {
	in := `"a` + string(rune(0xe0001)) + `b"`
	got := WireEscapeJSON([]byte(in))
	if string(got) != `"a\udb40\udc01b"` {
		t.Fatalf("WireEscapeJSON = %s", got)
	}
	var back string
	if err := json.Unmarshal(got, &back); err != nil || back != "a"+string(rune(0xe0001))+"b" {
		t.Fatalf("round trip = %q, %v", back, err)
	}
}

func TestBoundRedactedKeepsRunesWhole(t *testing.T) {
	in := strings.Repeat("ñ", 50)
	for max := 1; max <= 20; max++ {
		if got := BoundRedacted(in, max); !utf8.ValidString(got) || len(got) > max {
			t.Fatalf("BoundRedacted(max=%d) = %q", max, got)
		}
	}
}

func TestQuoteInputRedactsHiddenSecrets(t *testing.T) {
	for _, in := range []string{"Bearer secret123", "Bear\u202eer secret123", "to\u2060ken=secret123"} {
		if got := QuoteInput(in); strings.Contains(got, "secret123") || !strings.HasPrefix(got, `"`) {
			t.Fatalf("QuoteInput(%q) = %s", in, got)
		}
	}
}
