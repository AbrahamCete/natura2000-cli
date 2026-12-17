package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken stdout") }

func newMockApp(t *testing.T, handler http.HandlerFunc) (*App, *bytes.Buffer, *bytes.Buffer, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	var out, errBuf bytes.Buffer
	app := &App{
		Version: "0.1.0-test",
		Client:  iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0)),
		Stdin:   strings.NewReader(""),
		Stdout:  &out,
		Stderr:  &errBuf,
	}
	return app, &out, &errBuf, srv.Close
}

func TestCLIVersionHelpLayersAndExitCodes(t *testing.T) {
	var out, errBuf bytes.Buffer
	app := &App{Version: "1.2.3", Stdout: &out, Stderr: &errBuf}

	if code := app.Run(context.Background(), []string{"version"}); code != ExitOK {
		t.Fatalf("version exit=%d, want 0", code)
	}
	var ver map[string]string
	if err := json.Unmarshal(out.Bytes(), &ver); err != nil || ver["name"] != "natura2000-cli" || ver["version"] != "1.2.3" {
		t.Fatalf("unexpected version JSON: %q", out.String())
	}

	out.Reset()
	if code := app.Run(context.Background(), []string{"version", "--human"}); code != ExitOK || !strings.Contains(out.String(), "natura2000-cli 1.2.3") {
		t.Fatalf("version --human: code=%d out=%q", code, out.String())
	}

	out.Reset()
	if code := app.Run(context.Background(), []string{"layers"}); code != ExitOK {
		t.Fatalf("layers exit=%d", code)
	}
	var layers iepnb.LayersResult
	if err := json.Unmarshal(out.Bytes(), &layers); err != nil || layers.Count != 2 {
		t.Fatalf("unexpected layers JSON: %q", out.String())
	}

	out.Reset()
	if code := app.Run(context.Background(), []string{"help", "site"}); code != ExitOK || !strings.Contains(out.String(), "ES0000024") {
		t.Fatalf("help site: code=%d out=%q", code, out.String())
	}

	errBuf.Reset()
	if code := app.Run(context.Background(), []string{"help", "unknown"}); code != ExitUsage {
		t.Fatalf("help unknown exit=%d, want %d", code, ExitUsage)
	}

	// Stdout write error propagates as ExitUpstream (1)
	failApp := &App{Version: "1.2.3", Stdout: failWriter{}, Stderr: &errBuf}
	if code := failApp.Run(context.Background(), []string{"version"}); code != ExitUpstream {
		t.Fatalf("stdout write failure exit=%d, want %d", code, ExitUpstream)
	}
}

func TestCLIStrictFlagAndFilterValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "duplicate human flag", args: []string{"layers", "--human", "-human"}},
		{name: "duplicate limit flag", args: []string{"rn2000", "--limit", "5", "--limit=10"}},
		{name: "invalid utf8 argument", args: []string{"rn2000", "--query", "bad\xffutf8"}},
		{name: "empty query filter", args: []string{"rn2000", "--query", ""}},
		{name: "whitespace query filter", args: []string{"rn2000", "--query", "   "}},
		{name: "empty-folding punctuation query", args: []string{"rn2000", "--query", "---"}},
		{name: "wildcard query rejected", args: []string{"rn2000", "--query", "Doñana%"}},
		{name: "empty designation rejected", args: []string{"enp", "--designation", "   "}},
		{name: "invalid RN2000 type", args: []string{"rn2000", "--type", "Z"}},
		{name: "invalid scope", args: []string{"enp", "--scope", "espacial"}},
		{name: "missing coords on check", args: []string{"check", "--lat", "40.4"}},
		{name: "swapped coords on check", args: []string{"check", "--lat", "-3.7", "--lon", "40.4"}},
		{name: "leading zero limit rejected", args: []string{"rn2000", "--limit", "08"}},
		{name: "zero timeout rejected", args: []string{"rn2000", "--timeout", "0s"}},
		{name: "site missing code", args: []string{"site"}},
		{name: "site invalid code injection", args: []string{"site", "ES0000024' OR '1'='1"}},
		{name: "mcp rejects arguments", args: []string{"mcp", "--human"}},
		{name: "unknown command", args: []string{"bogus"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			app := &App{Version: "test", Stdout: &out, Stderr: &errBuf}
			code := app.Run(context.Background(), tc.args)
			if code != ExitUsage {
				t.Fatalf("args %v: got exit %d, want %d (out=%q err=%q)", tc.args, code, ExitUsage, out.String(), errBuf.String())
			}
		})
	}
}

func TestCLICommandsDataHumanSanitizationAndNotFound(t *testing.T) {
	app, out, errBuf, closeSrv := newMockApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cql := r.URL.Query().Get("cql_filter")
		if strings.Contains(cql, "ES9999999") {
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
			return
		}
		// Include ANSI CSI, 8-bit C1 CSI, and BiDi override in upstream name to verify sanitization.
		dirtyName := "\x1b[31mDoñana\x1b[0m\u009b2J\u202e"
		if r.URL.Path == "/geoserver/ENP/wfs" {
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp_2024.1","geometry":null,"properties":{"id_ref":"555","id_ref_es":"ES0000024","nombre":` + mustJSON(dirtyName) + `,"figura":"Parque Nacional","ambito":"Terrestre","superficie_ha":54251.70,"es_enp":true}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","id_ref_es":"ES0000024","nombre":` + mustJSON(dirtyName) + `,"figura":"C","desc_figura":"LIC/ZEC + ZEPA","ambito":"Terrestre","superficie_ha":128267.84,"es_rn2000":true}}]}`))
	})
	defer closeSrv()

	// 1. check JSON + negative lon accepted
	if code := app.Run(context.Background(), []string{"check", "--lat", "37.0", "--lon", "-6.45"}); code != ExitOK {
		t.Fatalf("check failed: code=%d err=%q", code, errBuf.String())
	}
	if strings.Contains(out.String(), "\u202e") || strings.Contains(out.String(), "\u009b") {
		t.Fatalf("JSON output did not escape C1/BiDi display controls: %q", out.String())
	}

	// 2. check --human strips ANSI/C1/BiDi
	out.Reset()
	errBuf.Reset()
	if code := app.Run(context.Background(), []string{"check", "--lat", "37.0", "--lon", "-6.45", "--human"}); code != ExitOK {
		t.Fatalf("check --human failed: code=%d err=%q", code, errBuf.String())
	}
	if strings.Contains(out.String(), "\x1b") || strings.Contains(out.String(), "\u009b") || strings.Contains(out.String(), "\u202e") {
		t.Fatalf("human output leaked terminal/BiDi control characters: %q", out.String())
	}
	if !strings.Contains(out.String(), "Doñana") || !strings.Contains(out.String(), "NOT a legal") {
		t.Fatalf("unexpected human check output: %q", out.String())
	}

	// 3. site ES9999999 returns exit 3 (not_found)
	out.Reset()
	errBuf.Reset()
	if code := app.Run(context.Background(), []string{"site", "ES9999999"}); code != ExitNotFound {
		t.Fatalf("site missing exit=%d, want %d (err=%q)", code, ExitNotFound, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), `"not_found"`) {
		t.Fatalf("expected not_found error JSON, got %q", errBuf.String())
	}

	// 4. site ES0000024 --human succeeds
	out.Reset()
	errBuf.Reset()
	if code := app.Run(context.Background(), []string{"site", "ES0000024", "--dataset", "rn2000", "--human"}); code != ExitOK {
		t.Fatalf("site found exit=%d (err=%q)", code, errBuf.String())
	}

	// 5. rn2000 & enp searches succeed
	out.Reset()
	errBuf.Reset()
	if code := app.Run(context.Background(), []string{"rn2000", "--query", "Doñana", "--type", "both", "--scope", "terrestrial", "--limit", "5"}); code != ExitOK {
		t.Fatalf("rn2000 search exit=%d (err=%q)", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := app.Run(context.Background(), []string{"enp", "--designation", "Parque Nacional", "--scope", "terrestre", "--human"}); code != ExitOK {
		t.Fatalf("enp search exit=%d (err=%q)", code, errBuf.String())
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// M11: All four human data views include source attribution, CC BY 4.0 license link, normalized extract notice, and local test override indicator.
func TestM11HumanViewsIncludeProvenanceLicenseAndLocalOverride(t *testing.T) {
	app, out, errBuf, closeSrv := newMockApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/geoserver/ENP/wfs" {
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp_2024.962","geometry":null,"properties":{"id_ref":"389013","id_ref_es":"ES702001","nombre":"El Teide","figura":"Parque Nacional","ambito":"Terrestre","es_enp":true}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana","figura":"C","desc_figura":"LIC/ZEC + ZEPA","ambito":"Terrestre","es_rn2000":true}}]}`))
	})
	defer closeSrv()

	commands := [][]string{
		{"layers", "--human"},
		{"check", "--lat", "37.0", "--lon", "-6.45", "--human"},
		{"rn2000", "--query", "Doñana", "--human"},
		{"site", "ES702001", "--dataset", "enp", "--human"},
	}

	for _, args := range commands {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			out.Reset()
			errBuf.Reset()
			if code := app.Run(context.Background(), args); code != ExitOK {
				t.Fatalf("cmd %v failed: code=%d err=%q", args, code, errBuf.String())
			}
			got := out.String()
			for _, want := range []string{
				"MITECO",
				"IEPNB",
				"https://creativecommons.org/licenses/by/4.0/",
				"LOCAL TEST",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("cmd %v human output missing %q:\n%s", args, want, got)
				}
			}
		})
	}
}

// L02: Human search output with positive numberMatched and empty feature page must not claim count was unverified.
func TestL02HumanSearchEmptyPageWithPositiveMatchedCount(t *testing.T) {
	app, out, errBuf, closeSrv := newMockApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":3,"numberReturned":0,"features":[]}`))
	})
	defer closeSrv()

	if code := app.Run(context.Background(), []string{"rn2000", "--query", "Doñana", "--human"}); code != ExitOK {
		t.Fatalf("rn2000 --human failed: code=%d err=%q", code, errBuf.String())
	}
	got := out.String()
	if strings.Contains(got, "did not report a verified match count") {
		t.Fatalf("human output contradicted matched: 3:\n%s", got)
	}
	if !strings.Contains(got, "matched: 3") {
		t.Fatalf("expected matched: 3 in output:\n%s", got)
	}
}
