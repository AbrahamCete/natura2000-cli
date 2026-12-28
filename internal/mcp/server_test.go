package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

const initReq = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test-client","version":"1.0"}}}`

func runSession(t *testing.T, client *iepnb.Client, lines []string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	in := strings.NewReader(strings.Join(lines, "\n") + "\n")
	if err := ServeStdio(context.Background(), client, "0.1.0-test", in, &out); err != nil {
		t.Fatalf("ServeStdio error: %v", err)
	}
	var resps []map[string]any
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid JSON response %q: %v", line, err)
		}
		resps = append(resps, m)
	}
	return resps
}

func TestMCPLifecycleToolsAndReadOnlyAnnotations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cql := r.URL.Query().Get("cql_filter")
		if strings.Contains(cql, "ES9999999") {
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
			return
		}
		if r.URL.Path == "/geoserver/ENP/wfs" {
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp_2024.1","geometry":null,"properties":{"id_ref":"555","id_ref_es":"ES0000024","nombre":"Doñana\u202e","figura":"Parque Nacional","ambito":"Terrestre","es_enp":true}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","id_ref_es":"ES0000024","nombre":"Doñana\u202e","figura":"C","desc_figura":"LIC/ZEC + ZEPA","ambito":"Terrestre","es_rn2000":true}}]}`))
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	lines := []string{
		`{"jsonrpc":"2.0","id":0,"method":"tools/list"}`, // pre-init rejected
		initReq,
		initNotif,
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`, // double init rejected
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"natura2000_list_layers","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"natura2000_check_point","arguments":{"lat":37.0,"lon":-6.45,"tolerance_m":10}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{"query":"Doñana","type":"both"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"natura2000_search_enp","arguments":{"designation":"Parque Nacional"}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"natura2000_get_site","arguments":{"code":"ES0000024"}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"natura2000_get_site","arguments":{"code":"ES9999999"}}}`,
	}

	var rawOut bytes.Buffer
	if err := ServeStdio(context.Background(), c, "0.1.0-test", strings.NewReader(strings.Join(lines, "\n")+"\n"), &rawOut); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	if strings.Contains(rawOut.String(), "\u202e") {
		t.Fatalf("wire output leaked unescaped BiDi control rune: %q", rawOut.String())
	}

	byID := map[float64]map[string]any{}
	sc := bufio.NewScanner(&rawOut)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if id, ok := m["id"].(float64); ok {
			byID[id] = m
		}
	}

	if byID[0]["error"] == nil {
		t.Fatal("expected pre-init tools/list error")
	}
	if byID[1]["result"] == nil {
		t.Fatalf("expected initialize success, got %v", byID[1])
	}
	if byID[2]["error"] == nil {
		t.Fatal("expected double initialize error")
	}
	if byID[3]["result"] == nil {
		t.Fatal("expected ping success")
	}

	// Verify all 10 tools and read-only annotations
	toolsList := byID[4]["result"].(map[string]any)["tools"].([]any)
	if len(toolsList) != 10 {
		t.Fatalf("expected 10 tools, got %d", len(toolsList))
	}
	for _, rawT := range toolsList {
		td := rawT.(map[string]any)
		ann := td["annotations"].(map[string]any)
		if ann["readOnlyHint"] != true || ann["destructiveHint"] != false || ann["idempotentHint"] != true || ann["openWorldHint"] != true {
			t.Fatalf("tool %v has unexpected annotations: %v", td["name"], ann)
		}
	}

	for _, id := range []float64{5, 6, 7, 8, 9} {
		res, ok := byID[id]["result"].(map[string]any)
		if !ok || res["isError"] == true {
			t.Fatalf("tool id=%v expected success, got %v", id, byID[id])
		}
		text := res["content"].([]any)[0].(map[string]any)["text"].(string)
		if strings.Contains(text, "\n  ") {
			t.Fatalf("expected compact JSON tool output (no pretty indentation), got %q", text)
		}
	}

	// id=10: verified empty miss -> isError: true with code not_found
	nfRes := byID[10]["result"].(map[string]any)
	if nfRes["isError"] != true {
		t.Fatalf("expected isError=true for not_found, got %v", nfRes)
	}
	nfText := nfRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(nfText, `"not_found"`) {
		t.Fatalf("expected not_found in tool error payload, got %q", nfText)
	}
}

func TestMCPProtocolHardeningChecks(t *testing.T) {
	deep := strings.Repeat(`{"a":`, 70) + `1` + strings.Repeat(`}`, 70)
	lines := []string{
		initReq,
		initNotif,
		// Malformed no-ID notifications must emit ZERO responses
		`{"jsonrpc":"2.0","method":"notifications/initialized","method":"dup"}`,
		`{"jsonrpc":"2.0","method":"notifications/bogus","result":{}}`,
		// Duplicate key in request
		`{"jsonrpc":"2.0","id":10,"id":11,"method":"ping"}`,
		// Unpaired UTF-16 surrogate in params
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"natura2000_get_site","arguments":{"code":"\uD800"}}}`,
		// Nesting depth > 64
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"natura2000_list_layers","arguments":{},"_meta":{"deep":` + deep + `}}}`,
		// Hybrid request/response envelope
		`{"jsonrpc":"2.0","id":14,"method":"ping","result":{}}`,
		// Pre-I/O invalid CQL wildcard rejected as -32602
		`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{"query":"Doñana%"}}}`,
		// Exact decimal boundary rounding rejected
		`{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"natura2000_check_point","arguments":{"lat":45.00000000000000001,"lon":-3.7}}}`,
	}

	resps := runSession(t, iepnb.NewClient(), lines)
	// Expected responses: init(1) + 6 errors (ids null, 12, 13, 14, 15, 16) = 7 total (0 from malformed notifications)
	if len(resps) != 7 {
		t.Fatalf("expected 7 responses (silent on malformed notifications), got %d: %v", len(resps), resps)
	}
	for i := 1; i < len(resps); i++ {
		if resps[i]["error"] == nil {
			t.Fatalf("response[%d] expected error, got %v", i, resps[i])
		}
	}
}

type blockingWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	started chan struct{}
	release chan struct{}
	blockID string
	once    sync.Once
}

func (bw *blockingWriter) Write(p []byte) (int, error) {
	if bw.blockID != "" && bytes.Contains(p, []byte(bw.blockID)) {
		bw.once.Do(func() { close(bw.started) })
		<-bw.release
	}
	bw.mu.Lock()
	defer bw.mu.Unlock()
	return bw.buf.Write(p)
}

func TestMCPIDReservationHeldThroughWriteCompletionAndCollisionEmitsNullID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	inR, inW := io.Pipe()
	bw := &blockingWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
		blockID: `"id":77`,
	}

	done := make(chan error, 1)
	go func() {
		done <- serveStdio(context.Background(), c, "test", inR, bw, defaultServeOptions())
	}()

	_, _ = io.WriteString(inW, initReq+"\n"+initNotif+"\n")
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":77,"method":"tools/call","params":{"name":"natura2000_list_layers","arguments":{}}}`+"\n")

	// Wait until the single writer goroutine is actively blocked writing response for id:77.
	select {
	case <-bw.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for response 77 to reach writer")
	}

	// Send a duplicate request with id:77 WHILE id:77's write has NOT yet completed.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":77,"method":"ping"}`+"\n")
	time.Sleep(50 * time.Millisecond)

	// Unblock writer and close stdin.
	close(bw.release)
	_ = inW.Close()

	if err := <-done; err != nil {
		t.Fatalf("serveStdio error: %v", err)
	}

	bw.mu.Lock()
	outStr := bw.buf.String()
	bw.mu.Unlock()

	if !strings.Contains(outStr, `"id":null`) || !strings.Contains(outStr, "duplicate in-flight request id") {
		t.Fatalf("expected uncorrelated id:null duplicate in-flight error while write was in progress, got:\n%s", outStr)
	}
}

func TestMCPCancellationAndTimeoutSemantics(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer func() {
		close(gate)
		srv.Close()
	}()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	// 1. Client cancellation suppresses response
	inR, inW := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- serveStdio(context.Background(), c, "test", inR, &out, serveOptions{
			toolTimeout:          5 * time.Second,
			eofDrainTimeout:      2 * time.Second,
			writeShutdownTimeout: 100 * time.Millisecond,
		})
	}()

	_, _ = io.WriteString(inW, initReq+"\n"+initNotif+"\n")
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":50,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`+"\n")
	<-started
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":50,"reason":"user abort"}}`+"\n")
	time.Sleep(50 * time.Millisecond)
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("cancel session err: %v", err)
	}
	if strings.Contains(out.String(), `"id":50`) {
		t.Fatalf("canceled request 50 should have suppressed response, got %q", out.String())
	}

	// 2. Server tool deadline emits explicit isError timeout response
	var out2 bytes.Buffer
	in2 := strings.NewReader(initReq + "\n" + initNotif + "\n" + `{"jsonrpc":"2.0","id":60,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}` + "\n")
	err := serveStdio(context.Background(), c, "test", in2, &out2, serveOptions{
		toolTimeout:          80 * time.Millisecond,
		eofDrainTimeout:      2 * time.Second,
		writeShutdownTimeout: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("timeout session err: %v", err)
	}
	if !strings.Contains(out2.String(), `"id":60`) || !strings.Contains(out2.String(), `\"code\":\"timeout\"`) || !strings.Contains(out2.String(), `"isError":true`) {
		t.Fatalf("expected explicit timeout reply for id 60, got %q", out2.String())
	}
}

func TestMCPResponseFrameSizeCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana","descripcion":"` + strings.Repeat("A", 4096) + `"}}]}`))
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	var out bytes.Buffer
	in := strings.NewReader(initReq + "\n" + initNotif + "\n" + `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"natura2000_get_site","arguments":{"code":"ES0000024","dataset":"rn2000"}}}` + "\n")
	opts := defaultServeOptions()
	opts.maxResponseFrame = 512
	if err := serveStdio(context.Background(), c, "test", in, &out, opts); err != nil {
		t.Fatalf("serveStdio: %v", err)
	}
	if !strings.Contains(out.String(), `\"code\":\"response_too_large\"`) || !strings.Contains(out.String(), `"isError":true`) {
		t.Fatalf("expected response_too_large fallback, got %q", out.String())
	}
}

func TestMCPBackpressureEOFDrainAndOversizedInputFrame(t *testing.T) {
	// 1. Oversized input frame (> 2 MiB) returns -32600 id:null
	huge := `{"jsonrpc":"2.0","id":1,"method":"ping","pad":"` + strings.Repeat("a", maxFrameBytes+64) + `"}`
	resps := runSession(t, iepnb.NewClient(), []string{huge})
	if len(resps) != 1 || resps[0]["error"] == nil {
		t.Fatalf("expected single -32600 error for oversized frame, got %v", resps)
	}

	// 2. Stalled stdout on EOF triggers bounded EOF drain timeout error
	bw := &blockingWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
		blockID: `"id":1`,
	}
	opts := serveOptions{
		toolTimeout:          time.Second,
		eofDrainTimeout:      80 * time.Millisecond,
		writeShutdownTimeout: 50 * time.Millisecond,
		maxResponseFrame:     maxFrameBytes,
	}
	err := serveStdio(context.Background(), iepnb.NewClient(), "test", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), bw, opts)
	close(bw.release)
	if err == nil || !strings.Contains(err.Error(), "draining stdout on EOF") {
		t.Fatalf("expected EOF drain timeout error, got %v", err)
	}
}
