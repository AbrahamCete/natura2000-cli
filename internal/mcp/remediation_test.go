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
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

const initNotif = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

// H04: Escaped ID budgeting, method-appropriate fallback, remeasurement, and empty-queue hard byte cap.
func TestH04ResponseFrameBudgetAndQueueBounds(t *testing.T) {
	t.Run("ping with 1.4M U+007F chars in ID emits small uncorrelated protocol error within 2 MiB", func(t *testing.T) {
		bigID := strings.Repeat("\x7f", 1_400_000)
		req := `{"jsonrpc":"2.0","id":"` + bigID + `","method":"ping"}` + "\n"
		var out bytes.Buffer
		if err := ServeStdio(context.Background(), iepnb.NewClient(), "test", strings.NewReader(req), &out); err != nil {
			t.Fatalf("ServeStdio: %v", err)
		}
		if out.Len() == 0 || out.Len() > maxFrameBytes {
			t.Fatalf("output bytes=%d exceeded maxFrameBytes=%d", out.Len(), maxFrameBytes)
		}
		var resp map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp["id"] != nil || resp["error"] == nil {
			t.Fatalf("expected uncorrelated id:null protocol error, got %v", resp)
		}
	})

	t.Run("ping with 400k U+009B chars in ID emits small uncorrelated protocol error", func(t *testing.T) {
		bigID := strings.Repeat("\u009b", 400_000)
		req := `{"jsonrpc":"2.0","id":"` + bigID + `","method":"ping"}` + "\n"
		var out bytes.Buffer
		if err := ServeStdio(context.Background(), iepnb.NewClient(), "test", strings.NewReader(req), &out); err != nil {
			t.Fatalf("ServeStdio: %v", err)
		}
		if out.Len() == 0 || out.Len() > maxFrameBytes {
			t.Fatalf("output bytes=%d exceeded maxFrameBytes=%d", out.Len(), maxFrameBytes)
		}
		if !strings.Contains(out.String(), `"id":null`) {
			t.Fatalf("expected uncorrelated id:null error, got %s", out.String())
		}
	})

	t.Run("tools/call with 351k U+007F chars in ID emits small error with zero GETs", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()
		c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

		bigID := strings.Repeat("\x7f", 351_000)
		in := initReq + "\n" + initNotif + "\n" + `{"jsonrpc":"2.0","id":"` + bigID + `","method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}` + "\n"
		var out bytes.Buffer
		if err := ServeStdio(context.Background(), c, "test", strings.NewReader(in), &out); err != nil {
			t.Fatalf("ServeStdio: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP GETs for unreplyable ID, got %d", hits.Load())
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) < 2 {
			t.Fatalf("expected 2 responses, got %d", len(lines))
		}
		if len(lines[1])+1 > maxFrameBytes {
			t.Fatalf("response frame exceeded 2 MiB: %d bytes", len(lines[1])+1)
		}
		if strings.Contains(lines[1], `"isError"`) {
			t.Fatalf("protocol error must not be disguised as tool result: %s", lines[1])
		}
	})

	t.Run("initialize with huge ASCII ID returns protocol error within 2 MiB, not tool result", func(t *testing.T) {
		// Keep total input <= 2 MiB
		bigID := strings.Repeat("a", maxFrameBytes-250)
		req := `{"jsonrpc":"2.0","id":"` + bigID + `","method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}` + "\n"
		var out bytes.Buffer
		if err := ServeStdio(context.Background(), iepnb.NewClient(), "test", strings.NewReader(req), &out); err != nil {
			t.Fatalf("ServeStdio: %v", err)
		}
		if out.Len() > maxFrameBytes {
			t.Fatalf("initialize output exceeded maxFrameBytes: %d", out.Len())
		}
		if strings.Contains(out.String(), `"isError"`) || strings.Contains(out.String(), `"content"`) {
			t.Fatalf("initialize overflow must return JSON-RPC error, not toolCallResult: %s", out.String())
		}
	})

	t.Run("non-tool tools/list overflow emits JSON-RPC error within frame cap", func(t *testing.T) {
		in := initReq + "\n" + initNotif + "\n" + `{"jsonrpc":"2.0","id":4,"method":"tools/list"}` + "\n"
		var out bytes.Buffer
		opts := defaultServeOptions()
		opts.maxResponseFrame = 512
		if err := serveStdio(context.Background(), iepnb.NewClient(), "test", strings.NewReader(in), &out, opts); err != nil {
			t.Fatalf("serveStdio: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lines, got %d", len(lines))
		}
		if len(lines[1])+1 > 512 {
			t.Fatalf("tools/list fallback exceeded 512 bytes: %d", len(lines[1])+1)
		}
		if strings.Contains(lines[1], `"content"`) || !strings.Contains(lines[1], `"error"`) {
			t.Fatalf("tools/list overflow must return JSON-RPC error: %s", lines[1])
		}
	})

	t.Run("empty writer queue refuses item exceeding maxWriterQueueBytes", func(t *testing.T) {
		q := newBoundedWriterQueue()
		oversized := writeItem{payload: make([]byte, maxWriterQueueBytes+1)}
		if admitted, _ := q.tryPush(oversized); admitted {
			t.Fatal("empty boundedWriterQueue must refuse item larger than maxWriterQueueBytes")
		}
	})
}

// H05: Pending non-tool replies reserve their IDs through write completion so a duplicate tools/call emits id:null -32600 with 0 GETs.
func TestH05NonToolRepliesReserveIDThroughWriteCompletion(t *testing.T) {
	cases := []struct {
		name     string
		firstReq string
		preInit  bool
	}{
		{name: "ping then tools/call", firstReq: `{"jsonrpc":"2.0","id":77,"method":"ping"}`, preInit: true},
		{name: "tools/list then tools/call", firstReq: `{"jsonrpc":"2.0","id":77,"method":"tools/list"}`, preInit: true},
		{name: "initialize then tools/call", firstReq: `{"jsonrpc":"2.0","id":77,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`, preInit: false},
		{name: "invalid params then tools/call", firstReq: `{"jsonrpc":"2.0","id":77,"method":"ping","params":{"bad":1}}`, preInit: true},
		{name: "unknown method then tools/call", firstReq: `{"jsonrpc":"2.0","id":77,"method":"no/such"}`, preInit: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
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

			if tc.preInit {
				_, _ = io.WriteString(inW, initReq+"\n"+initNotif+"\n")
			}
			_, _ = io.WriteString(inW, tc.firstReq+"\n")

			select {
			case <-bw.started:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for first reply id:77 to reach writer")
			}

			// While first reply for id:77 is still blocked in stdout.Write, send duplicate tools/call with id:77.
			_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":77,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`+"\n")
			time.Sleep(80 * time.Millisecond)

			close(bw.release)
			_ = inW.Close()

			if err := <-done; err != nil {
				t.Fatalf("serveStdio error: %v", err)
			}
			if hits.Load() != 0 {
				t.Fatalf("expected 0 HTTP GETs for duplicate id:77, got %d", hits.Load())
			}

			bw.mu.Lock()
			outStr := bw.buf.String()
			bw.mu.Unlock()
			if !strings.Contains(outStr, `"id":null`) || !strings.Contains(outStr, "duplicate in-flight request id") {
				t.Fatalf("expected uncorrelated id:null duplicate error, got:\n%s", outStr)
			}
			if strings.Count(outStr, `"id":77`) != 1 {
				t.Fatalf("expected exactly one correlated reply for id:77, got:\n%s", outStr)
			}
		})
	}
}

// H06: Async stdout backpressure with open stdin propagates delivery error instead of exiting nil (exit 0).
func TestH06AsyncBackpressureWithOpenStdinReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	inR, inW := io.Pipe()
	defer inW.Close() // keep stdin OPEN during backpressure timeout!

	// Block on the very first write (initialize reply) so writer queue fills up completely.
	bw := &blockingWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
		blockID: `"id":1`,
	}
	opts := serveOptions{
		toolTimeout:          2 * time.Second,
		eofDrainTimeout:      120 * time.Millisecond,
		writeShutdownTimeout: 50 * time.Millisecond,
		maxResponseFrame:     maxFrameBytes,
	}

	done := make(chan error, 1)
	go func() {
		done <- serveStdio(context.Background(), c, "test", inR, bw, opts)
	}()

	_, _ = io.WriteString(inW, initReq+"\n"+initNotif+"\n")
	<-bw.started

	// Fill writerQueueCapacity (32) with pings so the writer queue is completely full.
	for i := 0; i < writerQueueCapacity; i++ {
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":`+jsonInt(100+i)+`,"method":"ping"}`+"\n")
	}
	// Now send a tool call whose async worker will hit the full queue and time out while stdin remains open!
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":999,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`+"\n")

	select {
	case err := <-done:
		close(bw.release)
		if err == nil {
			t.Fatal("expected non-nil backpressure delivery error when async tool reply timed out, got nil (exit 0)")
		}
		if !strings.Contains(err.Error(), "backpressure") && !strings.Contains(err.Error(), "draining stdout") {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(bw.release)
		t.Fatal("serveStdio did not return promptly on async stdout backpressure")
	}

	// Control: short pause followed by consumer resume drains all frames cleanly with nil error.
	t.Run("short pause drain control succeeds cleanly", func(t *testing.T) {
		inR2, inW2 := io.Pipe()
		bw2 := &blockingWriter{
			started: make(chan struct{}),
			release: make(chan struct{}),
			blockID: `"id":1`,
		}
		opts2 := serveOptions{
			toolTimeout:          2 * time.Second,
			eofDrainTimeout:      2 * time.Second,
			writeShutdownTimeout: 100 * time.Millisecond,
			maxResponseFrame:     maxFrameBytes,
			rateInterval:         5 * time.Millisecond,
			rateBurst:            4,
		}
		done2 := make(chan error, 1)
		go func() {
			done2 <- serveStdio(context.Background(), c, "test", inR2, bw2, opts2)
		}()
		_, _ = io.WriteString(inW2, initReq+"\n"+initNotif+"\n")
		<-bw2.started
		for i := 0; i < 6; i++ {
			_, _ = io.WriteString(inW2, `{"jsonrpc":"2.0","id":`+jsonInt(200+i)+`,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`+"\n")
		}
		time.Sleep(60 * time.Millisecond)
		close(bw2.release)
		_ = inW2.Close()
		if err := <-done2; err != nil {
			t.Fatalf("short pause drain should succeed, got %v", err)
		}
		bw2.mu.Lock()
		gotLines := strings.Split(strings.TrimSpace(bw2.buf.String()), "\n")
		bw2.mu.Unlock()
		if len(gotLines) != 7 {
			t.Fatalf("expected 7 drained frames (init + 6 tools), got %d", len(gotLines))
		}
	})
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// M08: Root keys with unpaired surrogates, global container depth (64 vs 65), and global token budget across extensions.
func TestM08GlobalValidationRootKeysDepthAndTokenBudget(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	t.Run("root key with unpaired surrogate rejected with zero GETs", func(t *testing.T) {
		hits.Store(0)
		lines := []string{
			initReq,
			initNotif,
			`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}},"\ud800":1}`,
		}
		resps := runSession(t, c, lines)
		if hits.Load() != 0 {
			t.Fatalf("expected 0 GETs for surrogate root key, got %d", hits.Load())
		}
		if len(resps) != 2 || resps[1]["error"] == nil {
			t.Fatalf("expected error for surrogate root key, got %v", resps)
		}
	})

	t.Run("depth 64 passes and depth 65 fails with zero GETs", func(t *testing.T) {
		// root { (1) + params { (2) + _meta { (3) + 61 arrays = 64 containers (PASS)
		// root { (1) + params { (2) + _meta { (3) + 62 arrays = 65 containers (FAIL)
		arr61 := strings.Repeat("[", 61) + "1" + strings.Repeat("]", 61)
		arr62 := strings.Repeat("[", 62) + "1" + strings.Repeat("]", 62)

		hits.Store(0)
		lines := []string{
			initReq,
			initNotif,
			`{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"natura2000_list_layers","arguments":{},"_meta":{"data":` + arr61 + `}}}`,
			`{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{},"_meta":{"data":` + arr62 + `}}}`,
		}
		resps := runSession(t, c, lines)
		if hits.Load() != 0 {
			t.Fatalf("expected 0 GETs for depth-65 request, got %d", hits.Load())
		}
		byID := map[float64]map[string]any{}
		for _, r := range resps {
			if id, ok := r["id"].(float64); ok {
				byID[id] = r
			}
		}
		if byID[20]["result"] == nil {
			t.Fatalf("depth 64 should succeed, got %v", byID[20])
		}
		if byID[21]["error"] == nil {
			t.Fatalf("depth 65 should fail, got %v", byID[21])
		}
	})

	t.Run("token budget enforced globally across split extension keys", func(t *testing.T) {
		hits.Store(0)
		// 260,000 ints each -> 520,000+ tokens total (< 2 MiB frame size: "1," * 260000 = 520 KB * 2 = ~1.04 MiB)
		half := "[" + strings.Repeat("1,", 259_999) + "1]"
		req := `{"jsonrpc":"2.0","id":30,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}},"ext1":` + half + `,"ext2":` + half + `}`
		resps := runSession(t, c, []string{initReq, initNotif, req})
		if hits.Load() != 0 {
			t.Fatalf("expected 0 GETs for split token-budget overflow, got %d", hits.Load())
		}
		if len(resps) != 2 || resps[1]["error"] == nil {
			t.Fatalf("expected error for global token budget overflow, got %v", resps)
		}
	})
}

// M09: Tool dispatch enforces published JSON Schema enums and original string lengths with -32602 and zero GETs.
func TestM09ToolDispatchStrictSchemaConformance(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	padded101 := "  " + strings.Repeat("a", 99)
	padded33 := " " + strings.Repeat("A", 32)
	badCalls := []struct {
		name string
		req  string
	}{
		{name: "scope alias m outside enum", req: `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{"scope":"m"}}}`},
		{name: "type alias lic/zec outside enum", req: `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{"type":"lic/zec"}}}`},
		{name: "dataset ENP wrong case outside enum", req: `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"natura2000_get_site","arguments":{"code":"ES702001","dataset":"ENP"}}}`},
		{name: "query 101 runes padded exceeds maxLength 100", req: `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{"query":"` + padded101 + `"}}}`},
		{name: "code 33 runes padded exceeds maxLength 32", req: `{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"natura2000_get_site","arguments":{"code":"` + padded33 + `"}}}`},
	}

	for _, tc := range badCalls {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			resps := runSession(t, c, []string{initReq, initNotif, tc.req})
			if hits.Load() != 0 {
				t.Fatalf("expected 0 GETs for %s, got %d", tc.name, hits.Load())
			}
			if len(resps) != 2 {
				t.Fatalf("expected 2 responses, got %d", len(resps))
			}
			errObj, ok := resps[1]["error"].(map[string]any)
			if !ok || errObj["code"] != float64(-32602) {
				t.Fatalf("expected -32602 for %s, got %v", tc.name, resps[1])
			}
		})
	}
}

// M10: Upstream 429 cooldown prevents hammering on subsequent tool calls while keeping local metadata available.
func TestM10RateLimitingAndSharedThrottleCooldown(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	inR, inW := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- serveStdio(context.Background(), c, "test", inR, &out, defaultServeOptions())
	}()

	_, _ = io.WriteString(inW, initReq+"\n"+initNotif+"\n")
	// First call triggers HTTP 429 Retry-After: 20
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`+"\n")
	// Wait briefly for first call to complete and set shared cooldown
	deadline := time.Now().Add(2 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	// Subsequent 4 network calls must NOT hit the upstream server during the 20s Retry-After cooldown,
	// while local natura2000_list_layers must still succeed!
	for i := 11; i <= 14; i++ {
		_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":`+jsonInt(i)+`,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`+"\n")
	}
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"natura2000_list_layers","arguments":{}}}`+"\n")
	_ = inW.Close()

	if err := <-done; err != nil {
		t.Fatalf("serveStdio: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream GET before shared 429 cooldown stopped subsequent calls, got %d", hits.Load())
	}
	byID := map[float64]map[string]any{}
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err == nil {
			if id, ok := m["id"].(float64); ok {
				byID[id] = m
			}
		}
	}
	if res, ok := byID[15]["result"].(map[string]any); !ok || res["isError"] == true {
		t.Fatalf("local natura2000_list_layers must remain available during cooldown, got %v", byID[15])
	}
	if res, ok := byID[11]["result"].(map[string]any); !ok || res["isError"] != true {
		t.Fatalf("expected cooled-down network tool call to return isError=true, got %v", byID[11])
	}
}

// L07: Handshake requires valid notifications/initialized and validates clientInfo.title and capabilities.experimental.
func TestL07HandshakeReadinessAndInitializeSchemaValidation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	t.Run("call without notifications/initialized rejected", func(t *testing.T) {
		hits.Store(0)
		resps := runSession(t, c, []string{
			initReq,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`,
		})
		if hits.Load() != 0 {
			t.Fatalf("expected 0 GETs before notifications/initialized, got %d", hits.Load())
		}
		if len(resps) != 2 || resps[1]["error"] == nil {
			t.Fatalf("expected error before notifications/initialized, got %v", resps)
		}
	})

	t.Run("call after malformed notifications/initialized rejected", func(t *testing.T) {
		hits.Store(0)
		resps := runSession(t, c, []string{
			initReq,
			`{"jsonrpc":"2.0","method":"notifications/initialized","params":{"unexpected":1}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`,
		})
		if hits.Load() != 0 {
			t.Fatalf("expected 0 GETs after malformed notifications/initialized, got %d", hits.Load())
		}
		if len(resps) != 2 || resps[1]["error"] == nil {
			t.Fatalf("expected error after malformed notifications/initialized, got %v", resps)
		}
	})

	t.Run("invalid clientInfo.title and capabilities.experimental rejected", func(t *testing.T) {
		badInits := []string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1","title":5}}}`,
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"experimental":{"a":123}},"clientInfo":{"name":"t","version":"1"}}}`,
		}
		for _, req := range badInits {
			resps := runSession(t, c, []string{req})
			if len(resps) != 1 || resps[0]["error"] == nil {
				t.Fatalf("expected initialize error for %s, got %v", req, resps)
			}
		}
	})
}

// L08: Decoding MCP outer JSON once must not expose raw C1/BiDi display controls in result.content[0].text,
// while decoding inner JSON preserves the underlying values.
func TestL08InnerMCPTextEscapesDisplayControls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana\u202e\u009b","es_rn2000":true}}]}`))
	}))
	defer srv.Close()
	c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

	resps := runSession(t, c, []string{
		initReq,
		initNotif,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"natura2000_get_site","arguments":{"code":"ES0000024","dataset":"rn2000"}}}`,
	})
	if len(resps) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(resps))
	}
	text := resps[1]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if strings.Contains(text, "\u202e") || strings.Contains(text, "\u009b") {
		t.Fatalf("first-level decoded MCP text leaked raw display controls: %q", text)
	}
	var parsed iepnb.SiteLookupResult
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("inner JSON unmarshal failed: %v (text=%q)", err, text)
	}
	if len(parsed.Matches) != 1 || parsed.Matches[0].Name != "Doñana\u202e\u009b" {
		t.Fatalf("second-level JSON decode did not preserve underlying value: %+v", parsed)
	}
}

// M10 pacing + M05 MCP OWS error redaction checks.
func TestM10NormalPacingAndM05MCPOWSRedaction(t *testing.T) {
	t.Run("network tool calls are paced beyond burst while local metadata is unthrottled", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()
		c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

		var inBuf bytes.Buffer
		inBuf.WriteString(initReq + "\n" + initNotif + "\n")
		for i := 1; i <= 5; i++ {
			inBuf.WriteString(`{"jsonrpc":"2.0","id":` + jsonInt(10+i) + `,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}` + "\n")
		}
		var out bytes.Buffer
		opts := defaultServeOptions()
		opts.rateInterval = 50 * time.Millisecond
		opts.rateBurst = 2
		start := time.Now()
		if err := serveStdio(context.Background(), c, "test", &inBuf, &out, opts); err != nil {
			t.Fatalf("serveStdio: %v", err)
		}
		elapsed := time.Since(start)
		// 5 calls with burst=2 and interval=50ms require at least ~150ms of pacing (allow slight timer slack: >= 120ms).
		if elapsed < 120*time.Millisecond {
			t.Fatalf("5 rapid network calls completed too fast (%v); expected bounded pacing >= 120ms", elapsed)
		}
	})

	t.Run("MCP tool error redacts OWS XML apostrophe and BiDi URL canaries", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`<ows:ExceptionReport><ows:Exception><ows:ExceptionText>Failed https:/&#x202e;/audit.invalid/wfs?cql_filter=nombre='CANARY' bbox=CANARY,10.43,20.0,33.0,CRS:84</ows:ExceptionText></ows:Exception></ows:ExceptionReport>`))
		}))
		defer srv.Close()
		c := iepnb.NewClient(iepnb.WithBaseURL(srv.URL), iepnb.WithRetryDelay(0))

		resps := runSession(t, c, []string{
			initReq,
			initNotif,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"natura2000_search_rn2000","arguments":{}}}`,
		})
		if len(resps) != 2 {
			t.Fatalf("expected 2 responses, got %d", len(resps))
		}
		text := resps[1]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
		for _, leak := range []string{"CANARY", "audit.invalid", "10.43", "20.0", "33.0"} {
			if strings.Contains(text, leak) {
				t.Fatalf("decoded MCP tool error leaked %q: %q", leak, text)
			}
		}
	})
}
