package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/AbrahamCete/natura2000-cli/internal/forestry"
	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

// mockForestry answers every layer with one record.
type mockForestry struct {
	srv       *httptest.Server
	hits      atomic.Int32
	mu        sync.Mutex
	lastCQL   string
	searchOut string
}

func newMockForestry(t *testing.T) *mockForestry {
	t.Helper()
	m := &mockForestry{}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockForestry) client() *iepnb.Client {
	return iepnb.NewClient(iepnb.WithBaseURL(m.srv.URL), iepnb.WithRetryDelay(0))
}

func (m *mockForestry) handle(w http.ResponseWriter, r *http.Request) {
	m.hits.Add(1)
	m.mu.Lock()
	m.lastCQL = r.URL.Query().Get("cql_filter")
	out := m.searchOut
	m.mu.Unlock()
	if out == "" {
		out = collection(r.URL.Query().Get("typeNames"), `{"monte":"DEHESA \u0085\u202e\u200b BOYAL","nb_via":"CAÑADA REAL","iezh_name":"LAGUNA","nombre":"Doñana","nombre_provicia":"Madrid"}`)
	}
	_, _ = io.WriteString(w, out)
}

// collection is a one-feature WFS response for a qualified layer name.
func collection(layer, props string) string {
	_, name, _ := strings.Cut(layer, ":")
	return fmt.Sprintf(`{"type":"FeatureCollection","features":[{"type":"Feature","id":"%s.1","geometry":null,"properties":%s}],"totalFeatures":1,"numberMatched":1,"numberReturned":1,"timeStamp":"2026-12-24T23:11:25.026Z","crs":null}`, name, props)
}

// forestrySession runs a handshake plus the given lines and indexes the replies by numeric id.
func forestrySession(t *testing.T, m *mockForestry, lines ...string) map[int]map[string]any {
	t.Helper()
	byID := map[int]map[string]any{}
	for _, resp := range runSession(t, m.client(), append([]string{initReq, initNotif}, lines...)) {
		if id, ok := resp["id"].(float64); ok {
			byID[int(id)] = resp
		}
	}
	return byID
}

func toolText(resp map[string]any) (text string, isError bool) {
	res, _ := resp["result"].(map[string]any)
	if res == nil {
		return "", false
	}
	isError, _ = res["isError"].(bool)
	return res["content"].([]any)[0].(map[string]any)["text"].(string), isError
}

func callLine(id int, name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)
}

var forestryTools = []string{
	"natura2000_search_forests", "natura2000_search_vias_pecuarias", "natura2000_search_wetlands",
	"natura2000_search_designations", "natura2000_search_inventory",
}

func TestForestryToolsAnswer(t *testing.T) {
	m := newMockForestry(t)
	args := []string{`{"name":"dehesa","public_utility":true}`, `{"municipality":"47186","type":"canada"}`, `{"region":"Andalucía","limit":3}`, `{"type":"ramsar"}`, `{"lat":40.8,"lon":-3.97,"radius_m":500}`}
	var lines []string
	for i, name := range forestryTools {
		lines = append(lines, callLine(10+i, name, args[i]))
	}
	resps := forestrySession(t, m, lines...)
	for i, name := range forestryTools {
		text, isError := toolText(resps[10+i])
		if isError || !strings.Contains(text, forestry.AttributionText) || !strings.Contains(text, `"number_matched":1`) {
			t.Errorf("%s: %v", name, resps[10+i])
		}
		if strings.ContainsAny(text, "\u0085\u202e\u200b") {
			t.Errorf("%s: inner JSON has raw control or invisible runes", name)
		}
	}
}

func TestForestryArgumentsAreValidatedBeforeNetwork(t *testing.T) {
	m := newMockForestry(t)
	const forests = "natura2000_search_forests"
	bad := [][2]string{
		{forests, `{"limit":0}`},
		{forests, `{"lat":40.8}`},
		{forests, `{"lat":-3.97,"lon":40.8}`},
		{forests, `{"name":"   "}`},
		{forests, `{"name":"x","bogus":1}`},
		{forests, `{"code":"a' OR 1=1"}`},
		{forests, `{"public_utility":"yes"}`},
		{forests, `{"name":""}`},
		{forests, `{"lat":"40.8","lon":"-3.97"}`},
		{forests, `{"lat":45.00000000000000000001,"lon":0}`},
		{forests, `{"radius_m":10}`},
		{"natura2000_search_vias_pecuarias", `{"municipality":47186}`},
		{"natura2000_search_vias_pecuarias", `{"type":null}`},
		{"natura2000_search_designations", `{"type":"rn2000"}`},
		{"natura2000_search_inventory", `{"species":"abc"}`},
		{forests, `{"province":"Lisboa"}`},
		{forests, `{"ownership":"Montes Públicos"}`}, // the schema lists the exact values
		{forests, `{"limit":201}`},
		{forests, `{"name":"a%"}`},
		{"natura2000_search_designations", `{"type":"RAMSAR"}`},
	}
	var lines []string
	for i, b := range bad {
		lines = append(lines, callLine(20+i, b[0], b[1]))
	}
	// The in-flight cap is 16 calls, so send them in two sessions.
	resps := forestrySession(t, m, lines[:10]...)
	for id, r := range forestrySession(t, m, lines[10:]...) {
		if id >= 20 {
			resps[id] = r
		}
	}
	for i, b := range bad {
		rpcErr, _ := resps[20+i]["error"].(map[string]any)
		if rpcErr == nil || rpcErr["code"] != float64(-32602) {
			t.Errorf("%s %s: %v", b[0], b[1], resps[20+i])
		}
	}
	if n := m.hits.Load(); n != 0 {
		t.Errorf("invalid arguments caused %d requests", n)
	}
}

func TestForestryExactCoordinatesReachTheFilter(t *testing.T) {
	m := newMockForestry(t)
	forestrySession(t, m, callLine(2, "natura2000_search_inventory", `{"lat":40.8,"lon":-3.97,"radius_m":1500}`))
	if want := "BBOX(geom,-3.9877785,40.7864925,-3.9522215,40.8135075,'CRS:84')"; m.lastCQL != want {
		t.Errorf("cql = %s", m.lastCQL)
	}
}

func TestForestryCodeMissIsAToolError(t *testing.T) {
	m := newMockForestry(t)
	m.searchOut = `{"type":"FeatureCollection","features":[],"numberMatched":0,"numberReturned":0}`
	resps := forestrySession(t, m, callLine(2, "natura2000_search_forests", `{"code":"UPES1200039"}`))
	if text, isError := toolText(resps[2]); !isError || !strings.Contains(text, `"not_found"`) {
		t.Fatalf("response = %v", resps[2])
	}
}

func TestAllTenToolsAreReadOnlyWithClosedSchemas(t *testing.T) {
	raw, err := json.Marshal(listTools())
	if err != nil {
		t.Fatal(err)
	}
	var tools []struct {
		Name        string
		Description string
		InputSchema struct {
			AdditionalProperties *bool
			Properties           map[string]map[string]any
		}
		Annotations map[string]any
	}
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatal(err)
	}
	want := append([]string{"natura2000_check_point", "natura2000_search_rn2000", "natura2000_search_enp", "natura2000_get_site", "natura2000_list_layers"}, forestryTools...)
	if len(tools) != len(want) {
		t.Fatalf("tools = %d, want %d", len(tools), len(want))
	}
	for i, tool := range tools {
		if tool.Name != want[i] {
			t.Errorf("tool %d = %s, want %s", i, tool.Name, want[i])
		}
		for hint, value := range map[string]bool{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": true} {
			if tool.Annotations[hint] != value {
				t.Errorf("%s: %s = %v", tool.Name, hint, tool.Annotations[hint])
			}
		}
		if tool.InputSchema.AdditionalProperties == nil || *tool.InputSchema.AdditionalProperties {
			t.Errorf("%s accepts unknown properties", tool.Name)
		}
		for name, p := range tool.InputSchema.Properties {
			if p["description"] == nil {
				t.Errorf("%s.%s has no description", tool.Name, name)
			}
		}
		if i < 5 {
			continue
		}
		for _, shared := range []string{"code", "lat", "lon", "radius_m", "limit", "offset"} {
			if tool.InputSchema.Properties[shared] == nil {
				t.Errorf("%s misses %s", tool.Name, shared)
			}
		}
		if !strings.Contains(tool.Description, "not a legal boundary check") {
			t.Errorf("%s does not state the bounding-box caveat", tool.Name)
		}
		if got := strings.Contains(tool.Description, "units are inferred"); got != (tool.Name == "natura2000_search_inventory") {
			t.Errorf("%s mentions inferred units = %v", tool.Name, got)
		}
	}
}

// A 429 on a forestry tool starts the cooldown that every network tool shares, and a call
// refused by the cooldown must not extend it.
func TestForestryToolsShareTheCooldown(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	client := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))
	limiter := newToolRateLimiter(0, 0, 0)
	call := func(name string) string {
		resp := handleToolCall(context.Background(), client, limiter, json.RawMessage(`1`), json.RawMessage(fmt.Sprintf(`{"name":%q,"arguments":{}}`, name)))
		res, ok := resp.Result.(toolCallResult)
		if !ok || !res.IsError {
			t.Fatalf("%s: %+v", name, resp)
		}
		return res.Content[0].Text
	}
	call("natura2000_search_forests")
	until := limiter.cooldownUntil
	for _, name := range []string{"natura2000_search_vias_pecuarias", "natura2000_search_designations", "natura2000_search_enp"} {
		if text := call(name); !strings.Contains(text, `"rate_limited"`) {
			t.Errorf("%s: %s", name, text)
		}
	}
	if hits.Load() != 1 || !limiter.cooldownUntil.Equal(until) {
		t.Errorf("hits = %d, cooldown moved by %v", hits.Load(), limiter.cooldownUntil.Sub(until))
	}
}

func TestListLayersIncludesForestry(t *testing.T) {
	resps := forestrySession(t, newMockForestry(t), callLine(2, "natura2000_list_layers", `{}`))
	text, _ := toolText(resps[2])
	var out struct {
		Count    int
		Forestry forestry.LayerCatalog
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.Count != 2 || len(out.Forestry.Layers) != 7 {
		t.Fatalf("layers = %+v, err = %v", out, err)
	}
	for _, l := range out.Forestry.Layers {
		found := false
		for _, name := range forestryTools {
			found = found || l.MCPTool == name
		}
		if !found {
			t.Errorf("%s points to the unknown tool %s", l.WFSLayer, l.MCPTool)
		}
	}
}
