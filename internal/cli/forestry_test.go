package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/forestry"
	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

type harness struct {
	app            *App
	stdout, stderr bytes.Buffer
	hits           atomic.Int32
}

func newHarness(t *testing.T, handler http.HandlerFunc) *harness {
	t.Helper()
	h := &harness{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	h.app = &App{
		Version: "0.1.0",
		Client:  iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0)),
		Stdin:   strings.NewReader(""),
		Stdout:  &h.stdout,
		Stderr:  &h.stderr,
	}
	return h
}

func (h *harness) run(args ...string) int {
	h.stdout.Reset()
	h.stderr.Reset()
	return h.app.Run(context.Background(), args)
}

func (h *harness) errorBody(t *testing.T) cliErrorBody {
	t.Helper()
	var env cliErrorEnvelope
	if err := json.Unmarshal(h.stderr.Bytes(), &env); err != nil {
		t.Fatalf("stderr is not a JSON error: %v\n%s", err, h.stderr.String())
	}
	return env.Error
}

// oneRecord answers every layer with a single feature whose name carries hostile runes.
func oneRecord(w http.ResponseWriter, r *http.Request) {
	_, name, _ := strings.Cut(r.URL.Query().Get("typeNames"), ":")
	_, _ = fmt.Fprintf(w, `{"type":"FeatureCollection","features":[{"type":"Feature","id":"%s.1","geometry":null,"properties":{"monte":"DEHESA \u001b[31m\u0085\u202eBOYAL","nb_via":"CAÑADA","iezh_name":"LAGUNA","nombre":"Doñana","nombre_provicia":"Madrid","nm_long":1207.5}}],"numberMatched":7,"numberReturned":1}`, name)
}

func noRecords(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"type":"FeatureCollection","features":[],"numberMatched":0,"numberReturned":0}`)
}

func TestForestrySearchCommands(t *testing.T) {
	h := newHarness(t, oneRecord)
	tests := []struct {
		args []string
		text string
	}{
		{[]string{"forests", "--province", "Madrid", "--mup", "--limit", "1"}, "BOYAL"},
		{[]string{"vias", "--type=cordel", "--limit", "1"}, "length: 1207.5 m"},
		{[]string{"wetlands", "--region", "Aragón", "--limit", "1"}, "LAGUNA"},
		{[]string{"designations", "--type", "mab", "--limit", "1"}, "Doñana"},
		{[]string{"inventory", "--lat", "40.8", "--lon", "-3.97", "--limit", "1"}, "Plot Madrid"},
	}
	for _, tt := range tests {
		t.Run(tt.args[0], func(t *testing.T) {
			if code := h.run(tt.args...); code != ExitOK {
				t.Fatalf("exit = %d, stderr = %s", code, h.stderr.String())
			}
			var out struct {
				Dataset       string           `json:"dataset"`
				NumberMatched int              `json:"number_matched"`
				Truncated     bool             `json:"truncated"`
				NextOffset    int              `json:"next_offset"`
				Records       []map[string]any `json:"records"`
				Source        forestry.Source  `json:"source"`
			}
			if err := json.Unmarshal(h.stdout.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out.Dataset != tt.args[0] || out.NumberMatched != 7 || !out.Truncated || out.NextOffset != 1 || len(out.Records) != 1 || out.Source.License != "CC BY 4.0" {
				t.Errorf("output = %+v", out)
			}
			if strings.ContainsAny(h.stdout.String(), "\u0085\u202e\x1b") {
				t.Error("JSON output has raw control runes")
			}

			if code := h.run(append(tt.args, "--human")...); code != ExitOK {
				t.Fatalf("human exit = %d, stderr = %s", code, h.stderr.String())
			}
			human := h.stdout.String()
			for _, want := range []string{tt.text, "1 shown, 7 matched", "--offset 1", "Source: IEPNB / MITECO, CC BY 4.0", "loopback override active"} {
				if !strings.Contains(human, want) {
					t.Errorf("human output misses %q:\n%s", want, human)
				}
			}
			if strings.ContainsAny(human, "\u0085\u202e\x1b") {
				t.Error("human output has raw control runes")
			}
		})
	}
}

func TestForestryUsageErrorsExit2BeforeNetwork(t *testing.T) {
	h := newHarness(t, oneRecord)
	tests := map[string][]string{
		"unknown command":     {"nope"},
		"unknown flag":        {"forests", "--bogus", "x"},
		"flag of another cmd": {"wetlands", "--owner", "x"},
		"positional":          {"forests", "Madrid"},
		"repeated value":      {"forests", "--name", "a", "--name", "b"},
		"repeated via alias":  {"forests", "-name", "a", "--name=b"},
		"repeated bool":       {"forests", "--mup", "--mup"},
		"repeated human":      {"forests", "--human", "--human=false"},
		"bad bool":            {"forests", "--mup=maybe"},
		"blank filter":        {"forests", "--name", "  "},
		"empty filter":        {"forests", "--name="},
		"invisible filter":    {"forests", "--name", "\u200b"},
		"bidi filter":         {"forests", "--name", "a\u202eb"},
		"control filter":      {"forests", "--name", "a\u0085b"},
		"wildcard":            {"forests", "--name", "a%"},
		"missing value":       {"forests", "--name"},
		"flag as value":       {"forests", "--name", "--mup"},
		"limit zero":          {"forests", "--limit", "0"},
		"limit too high":      {"forests", "--limit", "201"},
		"limit leading zero":  {"forests", "--limit", "010"},
		"negative offset":     {"forests", "--offset", "-1"},
		"lat alone":           {"forests", "--lat", "40"},
		"radius alone":        {"forests", "--radius-m", "10"},
		"swapped coordinates": {"forests", "--lat", "-3.7", "--lon", "40.4"},
		"zero timeout":        {"forests", "--timeout", "0s"},
		"bad timeout":         {"forests", "--timeout", "soon"},
		"protected areas":     {"designations", "--type", "enp"},
		"mcp argument":        {"mcp", "--x"},
		"layers argument":     {"layers", "x"},
		"version argument":    {"version", "x"},
		"help topic":          {"help", "nope"},
		"help flag":           {"help", "--x"},
		"two help topics":     {"help", "vias", "forests"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			if code := h.run(args...); code != ExitUsage {
				t.Fatalf("exit = %d, stderr = %s", code, h.stderr.String())
			}
			if EffectiveHumanFlag(args) {
				if !strings.HasPrefix(h.stderr.String(), "Error: ") {
					t.Errorf("stderr = %q", h.stderr.String())
				}
			} else if body := h.errorBody(t); body.Code != "invalid_arguments" || body.Message == "" {
				t.Errorf("error = %+v", body)
			}
			if h.stdout.Len() != 0 {
				t.Errorf("stdout = %s", h.stdout.String())
			}
		})
	}
	if n := h.hits.Load(); n != 0 {
		t.Errorf("invalid input caused %d requests", n)
	}
}

func TestForestryExitCodes(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(code)
		}
	}
	tests := []struct {
		name    string
		handler http.HandlerFunc
		args    []string
		exit    int
		code    string
	}{
		{"empty search succeeds", noRecords, []string{"forests", "--name", "x"}, ExitOK, ""},
		{"missing code", noRecords, []string{"forests", "--code", "UPES1200039"}, ExitNotFound, "not_found"},
		{"rate limited", status(429), []string{"vias"}, ExitUpstream, "rate_limited"},
		{"server error", status(500), []string{"vias"}, ExitUpstream, "upstream_error"},
		{"route gone is not a missing record", status(404), []string{"forests", "--code", "UPES1200039"}, ExitUpstream, "upstream_error"},
		{"timeout", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, []string{"vias", "--timeout", "30ms"}, ExitUpstream, "timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.handler)
			if code := h.run(tt.args...); code != tt.exit {
				t.Fatalf("exit = %d, want %d: %s", code, tt.exit, h.stderr.String())
			}
			if tt.code == "" {
				return
			}
			if body := h.errorBody(t); body.Code != tt.code {
				t.Errorf("error = %+v", body)
			}
			h.run(append(tt.args, "--human")...)
			if !strings.HasPrefix(h.stderr.String(), "Error: ") {
				t.Errorf("human error = %q", h.stderr.String())
			}
		})
	}
}

func TestForestryOfflineCommands(t *testing.T) {
	h := newHarness(t, oneRecord)
	for _, args := range [][]string{{}, {"help"}, {"--help"}, {"-h"}, {"version"}, {"--version"}, {"version", "--human"}, {"layers"}, {"layers", "--human"}} {
		if code := h.run(args...); code != ExitOK || h.stdout.Len() == 0 {
			t.Errorf("%v: exit = %d, stdout = %q", args, code, h.stdout.String())
		}
	}
	for _, cmd := range []string{"forests", "vias", "wetlands", "designations", "inventory", "layers", "mcp", "version", "help"} {
		if code := h.run("help", cmd); code != ExitOK || !strings.HasPrefix(h.stdout.String(), "Usage: natura2000 "+cmd) {
			t.Errorf("help %s: exit = %d, stdout = %q", cmd, code, h.stdout.String())
		}
		h.run("help")
		if !strings.Contains(h.stdout.String(), "\n  "+cmd+" ") {
			t.Errorf("general help misses %s", cmd)
		}
	}
	if h.hits.Load() != 0 {
		t.Error("offline commands used the network")
	}
}

func TestHelpStatesDataCaveats(t *testing.T) {
	h := newHarness(t, oneRecord)
	for cmd, want := range map[string]string{
		"inventory":    "units are inferred",
		"layers":       "IFN4",
		"forests":      "Catalogue codes can repeat",
		"vias":         "37 of 50 provinces",
		"wetlands":     "10 of 17",
		"designations": "not a legal boundary check",
	} {
		if code := h.run("help", cmd); code != ExitOK || !strings.Contains(h.stdout.String(), want) {
			t.Errorf("help %s misses %q:\n%s", cmd, want, h.stdout.String())
		}
	}
}

func TestLayersKeepTheirFieldsAndAddForestry(t *testing.T) {
	h := newHarness(t, oneRecord)
	if code := h.run("layers"); code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	var out struct {
		Count        int               `json:"count"`
		Layers       []iepnb.LayerInfo `json:"layers"`
		MetadataNote string            `json:"metadata_note"`
		Source       iepnb.SourceInfo  `json:"source"`
		Forestry     struct {
			Layers []forestry.LayerInfo `json:"layers"`
		} `json:"forestry"`
	}
	if err := json.Unmarshal(h.stdout.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Count != 2 || len(out.Layers) != 2 || out.MetadataNote == "" || !out.Source.LocalTestOverride || len(out.Forestry.Layers) != 7 {
		t.Errorf("layers = %+v", out)
	}
	h.run("layers", "--human")
	for _, want := range []string{"RN2000:rn2000_2024", "ENP:enp_2024", "ifn4:ifn4parc_procesados", "natura2000 designations --type mab", "none of the eight Andalusian provinces"} {
		if !strings.Contains(h.stdout.String(), want) {
			t.Errorf("human layers miss %q:\n%s", want, h.stdout.String())
		}
	}
}

func TestPlaceholderViaCodeExits3(t *testing.T) {
	h := newHarness(t, oneRecord)
	if code := h.run("vias", "--code", "00000000000"); code != ExitNotFound {
		t.Fatalf("exit = %d, stderr = %s", code, h.stderr.String())
	}
	if body := h.errorBody(t); body.Code != "not_found" {
		t.Errorf("error = %+v", body)
	}
}

func TestForestryOutputFailuresExit1(t *testing.T) {
	h := newHarness(t, oneRecord)
	h.app.Stdout = failWriter{}
	for _, args := range [][]string{{"help"}, {"version"}, {"layers"}, {"forests"}, {"forests", "--human"}} {
		if code := h.run(args...); code != ExitUpstream || h.stderr.Len() == 0 {
			t.Errorf("%v: exit = %d, stderr = %q", args, code, h.stderr.String())
		}
	}
}

type stuckWriter struct{ release chan struct{} }

func (w stuckWriter) Write(p []byte) (int, error) { <-w.release; return len(p), nil }

func TestStuckOutputHonorsDeadlines(t *testing.T) {
	stuck := stuckWriter{release: make(chan struct{})}
	defer close(stuck.release)
	h := newHarness(t, oneRecord)
	h.app.Stdout = stuck
	done := make(chan int, 1)
	go func() { done <- h.app.Run(context.Background(), []string{"forests", "--timeout", "200ms"}) }()
	select {
	case code := <-done:
		if code != ExitUpstream {
			t.Errorf("exit = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stuck output blocked the command")
	}
}

func TestEchoedInputIsRedacted(t *testing.T) {
	h := newHarness(t, oneRecord)
	const arg = "Bear\u202eer secret123"
	for _, args := range [][]string{{"forests", "--bogus", "Bearer secret123"}, {"forests", "--Bearer secret123"}, {"forests", "-" + arg}, {"forests", "-" + arg + "=x"}, {"forests", "--province", "Bearer secret123"}} {
		if code := h.run(args...); code != ExitUsage || strings.Contains(h.stderr.String(), "secret123") {
			t.Errorf("%q: exit = %d, stderr = %s", args, code, h.stderr.String())
		}
	}
}
