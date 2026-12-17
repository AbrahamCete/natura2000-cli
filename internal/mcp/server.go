package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

const (
	defaultProtocolVersion      = "2025-06-18"
	maxFrameBytes               = 2 << 20 // 2 MiB per JSON-RPC input or output frame
	maxConcurrentToolCalls      = 4
	maxInflightToolCalls        = 16
	defaultToolTimeout          = 25 * time.Second
	eofDrainTimeout             = 5 * time.Second
	defaultWriteShutdownTimeout = 150 * time.Millisecond
	writerQueueCapacity         = maxInflightToolCalls + 16
	maxWriterQueueBytes         = 8 << 20 // 8 MiB aggregate queued stdout bytes
	maxInputQueueFrames         = 128
	maxInputQueueBytes          = 8 << 20 // 8 MiB aggregate queued stdin bytes
	maxJSONValidationDepth      = 64
	maxJSONValidationTokens     = 500_000
)

var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-06-18": true,
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type readEvent struct {
	line     []byte
	tooLarge bool
	err      error
}

type writeItem struct {
	payload []byte
	onDone  func()
}

type inflightEntry struct {
	token          uint64
	cancel         context.CancelFunc
	clientCanceled *atomic.Bool
}

type serveOptions struct {
	toolTimeout          time.Duration
	eofDrainTimeout      time.Duration
	writeShutdownTimeout time.Duration
	maxResponseFrame     int
}

func defaultServeOptions() serveOptions {
	return serveOptions{
		toolTimeout:          defaultToolTimeout,
		eofDrainTimeout:      eofDrainTimeout,
		writeShutdownTimeout: defaultWriteShutdownTimeout,
		maxResponseFrame:     maxFrameBytes,
	}
}

// ServeStdio runs a strictly read-only MCP JSON-RPC 2.0 server over stdin/stdout.
func ServeStdio(ctx context.Context, client *iepnb.Client, version string, stdin io.Reader, stdout io.Writer) error {
	return serveStdio(ctx, client, version, stdin, stdout, defaultServeOptions())
}

type boundedFrameQueue struct {
	mu          sync.Mutex
	items       []readEvent
	queuedBytes int
	closed      bool
	hasItem     chan struct{}
	hasSpace    chan struct{}
}

func newBoundedFrameQueue() *boundedFrameQueue {
	return &boundedFrameQueue{
		hasItem:  make(chan struct{}, 1),
		hasSpace: make(chan struct{}, 1),
	}
}

func signalNonBlocking(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (q *boundedFrameQueue) push(ctx context.Context, ev readEvent) bool {
	sz := len(ev.line)
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return false
		}
		if len(q.items) == 0 || (len(q.items) < maxInputQueueFrames && q.queuedBytes+sz <= maxInputQueueBytes) {
			q.items = append(q.items, ev)
			q.queuedBytes += sz
			q.mu.Unlock()
			signalNonBlocking(q.hasItem)
			return true
		}
		q.mu.Unlock()

		select {
		case <-q.hasSpace:
		case <-ctx.Done():
			return false
		}
	}
}

func (q *boundedFrameQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	signalNonBlocking(q.hasItem)
	signalNonBlocking(q.hasSpace)
}

func (q *boundedFrameQueue) pop(ctx context.Context) (readEvent, bool, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			ev := q.items[0]
			q.items[0] = readEvent{}
			q.items = q.items[1:]
			q.queuedBytes -= len(ev.line)
			q.mu.Unlock()
			signalNonBlocking(q.hasSpace)
			return ev, true, false
		}
		if q.closed {
			q.mu.Unlock()
			return readEvent{}, false, false
		}
		q.mu.Unlock()

		select {
		case <-q.hasItem:
		case <-ctx.Done():
			return readEvent{}, false, true
		}
	}
}

type boundedWriterQueue struct {
	mu          sync.Mutex
	items       []writeItem
	queuedBytes int
	closed      bool
	hasItem     chan struct{}
	hasSpace    chan struct{}
}

func newBoundedWriterQueue() *boundedWriterQueue {
	return &boundedWriterQueue{
		hasItem:  make(chan struct{}, 1),
		hasSpace: make(chan struct{}, 1),
	}
}

func (q *boundedWriterQueue) tryPush(item writeItem) (admitted bool, closed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false, true
	}
	if len(q.items) == 0 || (len(q.items) < writerQueueCapacity && q.queuedBytes+len(item.payload) <= maxWriterQueueBytes) {
		q.items = append(q.items, item)
		q.queuedBytes += len(item.payload)
		signalNonBlocking(q.hasItem)
		return true, false
	}
	return false, false
}

func (q *boundedWriterQueue) pop() (writeItem, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			it := q.items[0]
			q.items[0] = writeItem{}
			q.items = q.items[1:]
			q.queuedBytes -= len(it.payload)
			q.mu.Unlock()
			signalNonBlocking(q.hasSpace)
			return it, true
		}
		if q.closed {
			q.mu.Unlock()
			return writeItem{}, false
		}
		q.mu.Unlock()
		<-q.hasItem
	}
}

func (q *boundedWriterQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	signalNonBlocking(q.hasItem)
	signalNonBlocking(q.hasSpace)
}

func (q *boundedWriterQueue) closeAndDropPending() {
	q.mu.Lock()
	q.closed = true
	dropped := q.items
	q.items = nil
	q.queuedBytes = 0
	q.mu.Unlock()
	for _, it := range dropped {
		if it.onDone != nil {
			it.onDone()
		}
	}
	signalNonBlocking(q.hasItem)
	signalNonBlocking(q.hasSpace)
}

func serveStdio(ctx context.Context, client *iepnb.Client, version string, stdin io.Reader, stdout io.Writer, opts serveOptions) error {
	if client == nil {
		client = iepnb.NewClient()
	}
	if version == "" {
		version = "dev"
	}
	if opts.toolTimeout <= 0 {
		opts.toolTimeout = defaultToolTimeout
	}
	if opts.eofDrainTimeout <= 0 {
		opts.eofDrainTimeout = eofDrainTimeout
	}
	if opts.writeShutdownTimeout <= 0 {
		opts.writeShutdownTimeout = defaultWriteShutdownTimeout
	}
	if opts.maxResponseFrame <= 0 {
		opts.maxResponseFrame = maxFrameBytes
	}

	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()

	var writeErrMu sync.Mutex
	var fatalWriteErr error
	setWriteErr := func(err error) {
		writeErrMu.Lock()
		if fatalWriteErr == nil {
			fatalWriteErr = err
		}
		writeErrMu.Unlock()
	}
	getWriteErr := func() error {
		writeErrMu.Lock()
		defer writeErrMu.Unlock()
		return fatalWriteErr
	}

	outQ := newBoundedWriterQueue()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			item, ok := outQ.pop()
			if !ok {
				return
			}
			_, err := stdout.Write(item.payload)
			if item.onDone != nil {
				item.onDone()
			}
			if err != nil {
				setWriteErr(err)
				outQ.closeAndDropPending()
				sessionCancel()
				return
			}
		}
	}()

	eofCh := make(chan struct{})
	var eofAt atomic.Int64
	markEOF := func() {
		if eofAt.CompareAndSwap(0, time.Now().UnixNano()) {
			close(eofCh)
		}
	}

	encodeResponse := func(resp rpcResponse) ([]byte, error) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(resp); err != nil {
			return nil, err
		}
		payload := escapeJSONDisplayControls(buf.Bytes())
		if len(payload) > opts.maxResponseFrame {
			fallback := toolJSONResponse(resp.ID, map[string]any{
				"error": map[string]any{
					"code":    "response_too_large",
					"message": fmt.Sprintf("tool response exceeded %d-byte frame limit; reduce limit or narrow filters", opts.maxResponseFrame),
				},
			}, true)
			buf.Reset()
			enc2 := json.NewEncoder(&buf)
			enc2.SetEscapeHTML(false)
			if err := enc2.Encode(fallback); err != nil {
				return nil, err
			}
			payload = escapeJSONDisplayControls(buf.Bytes())
		}
		return payload, nil
	}

	sendWithCallback := func(resp rpcResponse, onDone func()) (enqueued bool, err error) {
		if werr := getWriteErr(); werr != nil {
			return false, werr
		}
		payload, err := encodeResponse(resp)
		if err != nil {
			return false, err
		}
		item := writeItem{payload: payload, onDone: onDone}

		if admitted, closed := outQ.tryPush(item); admitted {
			return true, nil
		} else if closed {
			if werr := getWriteErr(); werr != nil {
				return false, werr
			}
			return false, io.ErrClosedPipe
		}

		eofObserved := false
		deadline := time.Now().Add(opts.eofDrainTimeout)
		if ts := eofAt.Load(); ts != 0 {
			eofObserved = true
			deadline = time.Unix(0, ts).Add(opts.eofDrainTimeout)
		}
		rem := time.Until(deadline)
		if rem < 0 {
			rem = 0
		}
		timer := time.NewTimer(rem)
		defer timer.Stop()

		var watchEOF <-chan struct{}
		if !eofObserved {
			watchEOF = eofCh
		}

		for {
			if admitted, closed := outQ.tryPush(item); admitted {
				return true, nil
			} else if closed {
				if werr := getWriteErr(); werr != nil {
					return false, werr
				}
				return false, io.ErrClosedPipe
			}
			select {
			case <-outQ.hasSpace:
			case <-writerDone:
				if werr := getWriteErr(); werr != nil {
					return false, werr
				}
				return false, io.ErrClosedPipe
			case <-sessionCtx.Done():
				return false, getWriteErr()
			case <-watchEOF:
				eofObserved = true
				watchEOF = nil
				eofDL := time.Unix(0, eofAt.Load()).Add(opts.eofDrainTimeout)
				newRem := time.Until(eofDL)
				if newRem < 0 {
					newRem = 0
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(newRem)
			case <-timer.C:
				sessionCancel()
				if werr := getWriteErr(); werr != nil {
					return false, werr
				}
				if eofObserved {
					return false, errors.New("timed out draining stdout on EOF")
				}
				return false, errors.New("timed out waiting for stdout backpressure")
			}
		}
	}

	send := func(resp rpcResponse) error {
		_, err := sendWithCallback(resp, nil)
		return err
	}

	inQ := newBoundedFrameQueue()
	go readFrames(sessionCtx, stdin, inQ, markEOF)

	var inflightMu sync.Mutex
	inflight := map[string]inflightEntry{}
	var tokenSeq atomic.Uint64
	sem := make(chan struct{}, maxConcurrentToolCalls)
	var wg sync.WaitGroup
	initialized := false

	waitWorkers := func(budget time.Duration) (timedOut bool) {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		if budget <= 0 {
			sessionCancel()
			<-done
			return false
		}
		timer := time.NewTimer(budget)
		defer timer.Stop()
		select {
		case <-done:
			return false
		case <-ctx.Done():
			sessionCancel()
			<-done
			return false
		case <-timer.C:
			sessionCancel()
			<-done
			return true
		}
	}

	shutdown := func(drain time.Duration) error {
		if drain <= 0 {
			waitWorkers(0)
			outQ.closeAndDropPending()
			timer := time.NewTimer(opts.writeShutdownTimeout)
			defer timer.Stop()
			select {
			case <-writerDone:
			case <-timer.C:
			}
			return getWriteErr()
		}

		deadline := time.Now().Add(drain)
		if ts := eofAt.Load(); ts != 0 {
			eofDL := time.Unix(0, ts).Add(drain)
			if eofDL.Before(deadline) {
				deadline = eofDL
			}
		}

		workersTimedOut := waitWorkers(time.Until(deadline))
		outQ.close()

		if werr := getWriteErr(); werr != nil {
			outQ.closeAndDropPending()
			return werr
		}
		if workersTimedOut {
			outQ.closeAndDropPending()
			quick := time.NewTimer(opts.writeShutdownTimeout)
			defer quick.Stop()
			select {
			case <-writerDone:
			case <-quick.C:
			}
			if werr := getWriteErr(); werr != nil {
				return werr
			}
			if ctx.Err() != nil {
				return nil
			}
			return errors.New("timed out waiting for in-flight tool calls on EOF")
		}

		rem := time.Until(deadline)
		if rem <= 0 {
			select {
			case <-writerDone:
				return getWriteErr()
			default:
				sessionCancel()
				outQ.closeAndDropPending()
				if ctx.Err() != nil {
					return getWriteErr()
				}
				return errors.New("timed out draining stdout on EOF")
			}
		}
		timer := time.NewTimer(rem)
		defer timer.Stop()
		select {
		case <-writerDone:
			return getWriteErr()
		case <-ctx.Done():
			sessionCancel()
			outQ.closeAndDropPending()
			quick := time.NewTimer(opts.writeShutdownTimeout)
			defer quick.Stop()
			select {
			case <-writerDone:
			case <-quick.C:
			}
			return getWriteErr()
		case <-timer.C:
			sessionCancel()
			outQ.closeAndDropPending()
			if werr := getWriteErr(); werr != nil {
				return werr
			}
			return errors.New("timed out draining stdout on EOF")
		}
	}

	for {
		ev, ok, canceled := inQ.pop(sessionCtx)
		if canceled {
			return shutdown(0)
		}
		if !ok {
			return shutdown(opts.eofDrainTimeout)
		}

		if ev.err != nil {
			if werr := shutdown(0); werr != nil {
				return werr
			}
			return ev.err
		}
		if ev.tooLarge {
			if err := send(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: fmt.Sprintf("invalid request: frame exceeds %d-byte limit", maxFrameBytes)},
			}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		trimmed := trimJSONWhitespace(ev.line)
		if len(trimmed) == 0 {
			continue
		}
		if !utf8.Valid(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: invalid UTF-8"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if !json.Valid(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: malformed JSON"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if trimmed[0] != '{' {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: expected JSON object"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		raw, shape, err := parseTopLevelObject(trimmed)
		if err != nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + err.Error()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		// Classify no-ID notifications BEFORE rejecting duplicate keys or hybrid/malformed fields,
		// so invalid notifications never emit error responses.
		if !shape.hasID && shape.hasMethod {
			if shape.dupErr == nil && !shape.hasResultOrError && validateNoDuplicateKeysRecursive(trimmed, 0) == nil {
				var jrpc, method string
				if rawJrpc, ok := raw["jsonrpc"]; ok && json.Unmarshal(rawJrpc, &jrpc) == nil && jrpc == "2.0" {
					if rawMethod, ok := raw["method"]; ok && json.Unmarshal(rawMethod, &method) == nil && method == "notifications/cancelled" {
						if p, ok := raw["params"]; ok {
							if key, ok := parseCancelledNotificationParams(p); ok {
								inflightMu.Lock()
								if entry, exists := inflight[key]; exists {
									entry.clientCanceled.Store(true)
									entry.cancel()
								}
								inflightMu.Unlock()
							}
						}
					}
				}
			}
			continue
		}

		if shape.dupErr != nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + shape.dupErr.Error()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		var jrpc string
		if rawJrpc, ok := raw["jsonrpc"]; !ok || json.Unmarshal(rawJrpc, &jrpc) != nil || jrpc != "2.0" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: jsonrpc must be \"2.0\""}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		var method string
		if rawMethod, ok := raw["method"]; !ok || hasUnpairedUTF16Surrogate(rawMethod) || json.Unmarshal(rawMethod, &method) != nil || strings.TrimSpace(method) == "" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: method must be a non-empty string"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		idRaw := raw["id"]
		idKey, validID := canonicalRequestID(idRaw)
		if !validID {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: id must be a valid string or integer"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		// Never emit an error carrying an active in-flight ID (which could resolve the original
		// caller's pending request); emit an uncorrelated id:null -32600 error instead.
		inflightMu.Lock()
		_, dupInflight := inflight[idKey]
		inflightMu.Unlock()
		if dupInflight {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		// Reject ambiguous request/response hybrids carrying result or error alongside method.
		if shape.hasResultOrError {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: request must not contain result or error fields"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		var extErr error
		for k, v := range raw {
			if k == "jsonrpc" || k == "method" || k == "id" || k == "params" {
				continue
			}
			if err := validateNoDuplicateKeysRecursive(v, 0); err != nil {
				extErr = err
				break
			}
		}
		if extErr != nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + extErr.Error()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		params, hasParams := raw["params"]
		if hasParams {
			if err := validateNoDuplicateKeysRecursive(params, 0); err != nil {
				if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid params: " + err.Error()}}); serr != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return serr
				}
				continue
			}
		}

		switch method {
		case "initialize":
			if initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server already initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			resp, okInit := handleInitialize(idRaw, version, params, hasParams)
			if okInit {
				initialized = true
			}
			if err := send(resp); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "ping":
			if hasParams {
				if err := validateEmptyObjectParams(params); err != nil {
					if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid ping params: " + err.Error()}}); serr != nil {
						if werr := shutdown(0); werr != nil {
							return werr
						}
						return serr
					}
					continue
				}
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "tools/list":
			if !initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if hasParams {
				if err := validateToolsListParams(params); err != nil {
					if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/list params: " + err.Error()}}); serr != nil {
						if werr := shutdown(0); werr != nil {
							return werr
						}
						return serr
					}
					continue
				}
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{"tools": listTools()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "tools/call":
			if !initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if !hasParams {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: missing params"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}

			reqCtx, cancel := context.WithTimeout(sessionCtx, opts.toolTimeout)
			tok := tokenSeq.Add(1)
			clientCanceled := &atomic.Bool{}

			inflightMu.Lock()
			if _, dup := inflight[idKey]; dup {
				inflightMu.Unlock()
				cancel()
				if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if len(inflight) >= maxInflightToolCalls {
				inflightMu.Unlock()
				cancel()
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32000, Message: "server busy: too many concurrent tool calls"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			inflight[idKey] = inflightEntry{token: tok, cancel: cancel, clientCanceled: clientCanceled}
			inflightMu.Unlock()

			idCopy := append(json.RawMessage(nil), idRaw...)
			paramsCopy := append(json.RawMessage(nil), params...)

			wg.Add(1)
			go func() {
				defer wg.Done()
				var releaseOnce sync.Once
				releaseID := func() {
					releaseOnce.Do(func() {
						inflightMu.Lock()
						if cur, exists := inflight[idKey]; exists && cur.token == tok {
							delete(inflight, idKey)
						}
						inflightMu.Unlock()
					})
				}
				handedToWriter := false
				defer func() {
					cancel()
					if !handedToWriter {
						releaseID()
					}
				}()

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-reqCtx.Done():
					if !clientCanceled.Load() && sessionCtx.Err() == nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
						if enq, _ := sendWithCallback(toolJSONResponse(idCopy, map[string]any{
							"error": map[string]any{
								"code":    "timeout",
								"message": "tool call timed out waiting for execution slot",
							},
						}, true), releaseID); enq {
							handedToWriter = true
						}
					}
					return
				}

				resp := handleToolCall(reqCtx, client, idCopy, paramsCopy)
				if clientCanceled.Load() || sessionCtx.Err() != nil {
					return
				}
				if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
					if enq, _ := sendWithCallback(toolJSONResponse(idCopy, map[string]any{
						"error": map[string]any{
							"code":    "timeout",
							"message": "tool call timed out",
						},
					}, true), releaseID); enq {
						handedToWriter = true
					}
					return
				}
				if reqCtx.Err() != nil {
					return
				}
				if enq, _ := sendWithCallback(resp, releaseID); enq {
					handedToWriter = true
				}
			}()

		default:
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", method)}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
		}
	}
}

func readFrames(ctx context.Context, r io.Reader, out *boundedFrameQueue, markEOF func()) {
	defer func() {
		markEOF()
		out.close()
	}()
	br := bufio.NewReaderSize(r, 64*1024)
	var buf bytes.Buffer

	for {
		buf.Reset()
		tooLarge := false
		for {
			chunk, err := br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				if !tooLarge {
					if buf.Len()+len(chunk) > maxFrameBytes {
						tooLarge = true
						buf.Reset()
					} else {
						buf.Write(chunk)
					}
				}
				continue
			}
			if !tooLarge {
				if buf.Len()+len(chunk) > maxFrameBytes {
					tooLarge = true
					buf.Reset()
				} else {
					buf.Write(chunk)
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					if tooLarge {
						out.push(ctx, readEvent{tooLarge: true})
					} else if buf.Len() > 0 {
						line := append([]byte(nil), buf.Bytes()...)
						out.push(ctx, readEvent{line: line})
					}
					return
				}
				out.push(ctx, readEvent{err: err})
				return
			}
			ev := readEvent{tooLarge: tooLarge}
			if !tooLarge {
				ev.line = append([]byte(nil), buf.Bytes()...)
			}
			if !out.push(ctx, ev) {
				return
			}
			break
		}
	}
}

func escapeJSONDisplayControls(raw []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if shouldEscapeDisplayRune(r) {
			fmt.Fprintf(&out, "\\u%04x", r)
		} else {
			out.Write(raw[i : i+size])
		}
		i += size
	}
	return out.Bytes()
}

func shouldEscapeDisplayRune(r rune) bool {
	return r == 0x7f ||
		(r >= 0x80 && r <= 0x9f) ||
		r == 0x061c ||
		r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x2028 || r == 0x2029
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var v uint16
	for i := 0; i < 4; i++ {
		c := b[i]
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= uint16(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

// hasUnpairedUTF16Surrogate scans raw JSON bytes and returns true if any JSON string
// literal contains an unpaired UTF-16 surrogate escape (\uD800..\uDFFF).
func hasUnpairedUTF16Surrogate(raw []byte) bool {
	inString := false
	for i := 0; i < len(raw); {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			i++
			continue
		}
		if c == '"' {
			inString = false
			i++
			continue
		}
		if c != '\\' {
			i++
			continue
		}
		if i+1 >= len(raw) {
			return false
		}
		if raw[i+1] != 'u' {
			i += 2
			continue
		}
		if i+6 > len(raw) {
			return true
		}
		u1, ok := parseHex4(raw[i+2 : i+6])
		if !ok {
			return true
		}
		if u1 >= 0xDC00 && u1 <= 0xDFFF {
			return true
		}
		if u1 >= 0xD800 && u1 <= 0xDBFF {
			if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return true
			}
			u2, ok2 := parseHex4(raw[i+8 : i+12])
			if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
				return true
			}
			i += 12
			continue
		}
		i += 6
	}
	return false
}

func trimJSONWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && isJSONWhitespace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONWhitespace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func canonicalRequestID(raw json.RawMessage) (string, bool) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		if hasUnpairedUTF16Surrogate(trimmed) {
			return "", false
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return "s:" + s, true
	}
	if (trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-' {
		n, err := iepnb.ParsePlainJSONInt64(trimmed)
		if err != nil {
			return "", false
		}
		return "n:" + strconv.FormatInt(n, 10), true
	}
	return "", false
}

func parseCancelledNotificationParams(raw json.RawMessage) (string, bool) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return "", false
	}
	var reqIDRaw json.RawMessage
	var hasReqID bool
	for k, v := range fields {
		switch k {
		case "requestId":
			reqIDRaw = v
			hasReqID = true
		case "reason":
			tv := trimJSONWhitespace(v)
			if len(tv) == 0 || tv[0] != '"' {
				return "", false
			}
			var s string
			if err := json.Unmarshal(tv, &s); err != nil {
				return "", false
			}
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return "", false
			}
		default:
			return "", false
		}
	}
	if !hasReqID {
		return "", false
	}
	return canonicalRequestID(reqIDRaw)
}

type topLevelEnvelopeShape struct {
	hasID            bool
	hasMethod        bool
	hasResultOrError bool
	dupErr           error
}

func parseTopLevelObject(raw []byte) (map[string]json.RawMessage, topLevelEnvelopeShape, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, topLevelEnvelopeShape{}, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, topLevelEnvelopeShape{}, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage)
	var shape topLevelEnvelopeShape
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, topLevelEnvelopeShape{}, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, topLevelEnvelopeShape{}, errors.New("expected string key")
		}
		switch key {
		case "id":
			shape.hasID = true
		case "method":
			shape.hasMethod = true
		case "result", "error":
			shape.hasResultOrError = true
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, topLevelEnvelopeShape{}, err
		}
		if _, exists := fields[key]; exists {
			if shape.dupErr == nil {
				shape.dupErr = fmt.Errorf("duplicate key %q", key)
			}
			continue
		}
		fields[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, topLevelEnvelopeShape{}, err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, topLevelEnvelopeShape{}, errors.New("unterminated JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, topLevelEnvelopeShape{}, errors.New("unexpected trailing tokens")
	}
	return fields, shape, nil
}

func parseObjectNoDuplicateKeys(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string key")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		fields[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("unterminated JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens")
	}
	return fields, nil
}

// validateNoDuplicateKeysRecursive validates a JSON value in a single streaming pass without
// recursively copying subtrees, enforcing depth 64, token budget, duplicate keys, and valid UTF-16 surrogates.
func validateNoDuplicateKeysRecursive(raw []byte, startDepth int) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON value")
	}
	if hasUnpairedUTF16Surrogate(trimmed) {
		return errors.New("invalid UTF-16 surrogate escape")
	}
	type container struct {
		isObject  bool
		expectKey bool
		seen      map[string]struct{}
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var stack []container
	tokens := 0

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if len(stack) != 0 || tokens == 0 {
				return errors.New("incomplete JSON value")
			}
			return nil
		}
		if err != nil {
			return errors.New("invalid JSON value")
		}
		tokens++
		if tokens > maxJSONValidationTokens {
			return errors.New("JSON token budget exceeded")
		}

		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{':
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					if stack[len(stack)-1].expectKey {
						return errors.New("expected string key")
					}
					stack[len(stack)-1].expectKey = true
				}
				if startDepth+len(stack)+1 > maxJSONValidationDepth {
					return errors.New("JSON nesting depth exceeded")
				}
				stack = append(stack, container{isObject: true, expectKey: true, seen: make(map[string]struct{}, 4)})
			case '[':
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					if stack[len(stack)-1].expectKey {
						return errors.New("expected string key")
					}
					stack[len(stack)-1].expectKey = true
				}
				if startDepth+len(stack)+1 > maxJSONValidationDepth {
					return errors.New("JSON nesting depth exceeded")
				}
				stack = append(stack, container{isObject: false})
			case '}':
				if len(stack) == 0 || !stack[len(stack)-1].isObject || !stack[len(stack)-1].expectKey {
					return errors.New("unexpected closing brace")
				}
				stack = stack[:len(stack)-1]
			case ']':
				if len(stack) == 0 || stack[len(stack)-1].isObject {
					return errors.New("unexpected closing bracket")
				}
				stack = stack[:len(stack)-1]
			}
			continue
		}

		if len(stack) > 0 && stack[len(stack)-1].isObject {
			top := &stack[len(stack)-1]
			if top.expectKey {
				key, ok := tok.(string)
				if !ok {
					return errors.New("expected string key")
				}
				if _, dup := top.seen[key]; dup {
					return fmt.Errorf("duplicate key %q", key)
				}
				top.seen[key] = struct{}{}
				top.expectKey = false
			} else {
				top.expectKey = true
			}
		} else if len(stack) == 0 && tokens > 1 {
			return errors.New("unexpected trailing tokens")
		}
	}
}

func validateMetaObject(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("_meta must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		if err := validateNoDuplicateKeysRecursive(v, 1); err != nil {
			return err
		}
		if k == "progressToken" && !isValidProgressToken(v) {
			return errors.New("_meta.progressToken must be a string or number")
		}
	}
	return nil
}

func isValidProgressToken(raw json.RawMessage) bool {
	tv := trimJSONWhitespace(raw)
	if len(tv) == 0 {
		return false
	}
	if tv[0] == '"' {
		var s string
		return json.Unmarshal(tv, &s) == nil
	}
	if (tv[0] >= '0' && tv[0] <= '9') || tv[0] == '-' {
		return json.Valid(tv)
	}
	return false
}

func validateEmptyObjectParams(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		if k != "_meta" {
			return fmt.Errorf("unexpected parameter %q", k)
		}
		if err := validateMetaObject(v); err != nil {
			return err
		}
	}
	return nil
}

func validateToolsListParams(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		switch k {
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return err
			}
		case "cursor":
			tv := trimJSONWhitespace(v)
			if len(tv) == 0 || tv[0] != '"' {
				return errors.New("cursor must be a string")
			}
			var s string
			if err := json.Unmarshal(tv, &s); err != nil {
				return errors.New("cursor must be a string")
			}
			if s != "" {
				return errors.New("invalid cursor: pagination is not supported")
			}
		default:
			return fmt.Errorf("unexpected parameter %q", k)
		}
	}
	return nil
}

func validateClientCapabilities(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("capabilities must be a JSON object")
	}
	if err := validateNoDuplicateKeysRecursive(trimmed, 0); err != nil {
		return err
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		tv := trimJSONWhitespace(v)
		switch k {
		case "roots":
			if len(tv) == 0 || tv[0] != '{' {
				return errors.New("capabilities.roots must be a JSON object")
			}
			rootFields, err := parseObjectNoDuplicateKeys(tv)
			if err != nil {
				return err
			}
			if lc, ok := rootFields["listChanged"]; ok {
				tlc := trimJSONWhitespace(lc)
				if !bytes.Equal(tlc, []byte("true")) && !bytes.Equal(tlc, []byte("false")) {
					return errors.New("capabilities.roots.listChanged must be a boolean")
				}
			}
		case "sampling":
			if len(tv) == 0 || tv[0] != '{' {
				return errors.New("capabilities.sampling must be a JSON object")
			}
		case "elicitation":
			if len(tv) == 0 || tv[0] != '{' {
				return errors.New("capabilities.elicitation must be a JSON object")
			}
		case "experimental":
			if len(tv) == 0 || tv[0] != '{' {
				return errors.New("capabilities.experimental must be a JSON object")
			}
		}
	}
	return nil
}

func handleInitialize(id json.RawMessage, version string, rawParams json.RawMessage, hasParams bool) (rpcResponse, bool) {
	if !hasParams {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: params object is required"}}, false
	}
	trimmed := trimJSONWhitespace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: expected JSON object"}}, false
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
	}
	if rawMeta, ok := fields["_meta"]; ok {
		if err := validateMetaObject(rawMeta); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
		}
	}
	rawProto, okProto := fields["protocolVersion"]
	var protoReq string
	if !okProto || len(trimJSONWhitespace(rawProto)) == 0 || trimJSONWhitespace(rawProto)[0] != '"' || json.Unmarshal(rawProto, &protoReq) != nil || strings.TrimSpace(protoReq) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: protocolVersion must be a non-empty string"}}, false
	}
	rawCaps, okCaps := fields["capabilities"]
	if !okCaps {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: capabilities must be a JSON object"}}, false
	}
	if err := validateClientCapabilities(rawCaps); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
	}
	rawClient, okClient := fields["clientInfo"]
	trimmedClient := trimJSONWhitespace(rawClient)
	if !okClient || len(trimmedClient) == 0 || trimmedClient[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo must be a JSON object"}}, false
	}
	if err := validateNoDuplicateKeysRecursive(trimmedClient, 0); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo: " + err.Error()}}, false
	}
	clientFields, err := parseObjectNoDuplicateKeys(trimmedClient)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo: " + err.Error()}}, false
	}
	var clientName string
	if rn, ok := clientFields["name"]; !ok || len(trimJSONWhitespace(rn)) == 0 || trimJSONWhitespace(rn)[0] != '"' || json.Unmarshal(rn, &clientName) != nil || strings.TrimSpace(clientName) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.name must be a non-empty string"}}, false
	}
	var clientVer string
	if rv, ok := clientFields["version"]; !ok || len(trimJSONWhitespace(rv)) == 0 || trimJSONWhitespace(rv)[0] != '"' || json.Unmarshal(rv, &clientVer) != nil || strings.TrimSpace(clientVer) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.version must be a non-empty string"}}, false
	}

	proto := defaultProtocolVersion
	if supportedProtocolVersions[protoReq] {
		proto = protoReq
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "natura2000-cli", "version": version},
		},
	}, true
}

func listTools() []toolDefinition {
	ro := toolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   true,
	}
	return []toolDefinition{
		{
			Name:        "natura2000_check_point",
			Description: "Concurrently screen a WGS84 point in Spain (lat [26, 45], lon [-20, 6]) against both MITECO IEPNB Red Natura 2000 (RN2000:rn2000_2024) and Espacios Naturales Protegidos (ENP:enp_2024) via WFS 2.0.0 CRS:84 bounding-box screening. Informational envelope screening only — NOT a legal protected-area boundary certificate.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"lat", "lon"},
				"properties": map[string]any{
					"lat":         map[string]any{"type": "number", "minimum": iepnb.SpainMinLat, "maximum": iepnb.SpainMaxLat, "description": "WGS84 latitude in Spain [26, 45]."},
					"lon":         map[string]any{"type": "number", "minimum": iepnb.SpainMinLon, "maximum": iepnb.SpainMaxLon, "description": "WGS84 longitude in Spain [-20, 6]."},
					"tolerance_m": map[string]any{"type": "integer", "minimum": iepnb.MinCheckToleranceM, "maximum": iepnb.MaxCheckToleranceM, "description": "Screening bounding-box half-width in meters (default 10, range 1-5000)."},
					"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": iepnb.MaxCheckLimit, "description": "Maximum sites to return per layer (default 20, range 1-100)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "natura2000_search_rn2000",
			Description: "Search Spain's Red Natura 2000 sites (RN2000:rn2000_2024, 1,862 sites) via MITECO IEPNB WFS 2.0.0 JSON by optional name substring, designation type (A=ZEPA, B=LIC/ZEC, C=LIC/ZEC+ZEPA), and terrestrial/marine scope.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "minLength": 1, "maxLength": 100, "description": "Case-insensitive site name substring (no wildcards or CQL operators)."},
					"type":  map[string]any{"type": "string", "enum": iepnb.ValidRN2000Types, "description": "Designation type: A (ZEPA), B (LIC/ZEC), C (LIC/ZEC + ZEPA), zepa, lic, zec, or both."},
					"scope": map[string]any{"type": "string", "enum": iepnb.ValidScopes, "description": "Scope: terrestre, marino, mixto, terrestrial, marine, or mixed."},
					"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": iepnb.MaxSearchLimit, "description": "Maximum sites to return (default 20, range 1-200)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "natura2000_search_enp",
			Description: "Search Spain's Espacios Naturales Protegidos (ENP:enp_2024, 1,934 protected areas including National Parks) via MITECO IEPNB WFS 2.0.0 JSON by optional name substring, designation figure (e.g. 'Parque Nacional'), and terrestrial/marine scope.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"query":       map[string]any{"type": "string", "minLength": 1, "maxLength": 100, "description": "Case-insensitive site name substring (no wildcards or CQL operators)."},
					"designation": map[string]any{"type": "string", "minLength": 1, "maxLength": 100, "description": "Case-insensitive designation substring (e.g. 'Parque Nacional', 'Reserva Natural')."},
					"scope":       map[string]any{"type": "string", "enum": iepnb.ValidScopes, "description": "Scope: terrestre, marino, mixto, terrestrial, marine, or mixed."},
					"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": iepnb.MaxSearchLimit, "description": "Maximum sites to return (default 20, range 1-200)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "natura2000_get_site",
			Description: "Look up a protected area by exact official code (id_ref / id_ref_es, e.g. ES0000024 for Doñana or ES702001 for El Teide) across RN2000 and/or ENP. Returns isError=true with code 'not_found' on verified empty miss.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"code"},
				"properties": map[string]any{
					"code":    map[string]any{"type": "string", "minLength": 2, "maxLength": 32, "description": "Exact official site code (e.g. ES0000024, ES702001, 389013)."},
					"dataset": map[string]any{"type": "string", "enum": iepnb.ValidDatasets, "description": "Dataset selector: all (default), rn2000, or enp."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "natura2000_list_layers",
			Description: "List the 2 verified MITECO IEPNB GeoServer WFS 2.0.0 layers (RN2000:rn2000_2024 and ENP:enp_2024, CC-BY 4.0) without making network requests.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{},
			},
			Annotations: ro,
		},
	}
}

func parseStrictArgs(raw json.RawMessage, allowed map[string]bool) (map[string]json.RawMessage, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("arguments must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return nil, err
	}
	for k, v := range fields {
		if !allowed[k] {
			return nil, fmt.Errorf("unknown argument %q", k)
		}
		if bytes.Equal(trimJSONWhitespace(v), []byte("null")) {
			return nil, fmt.Errorf("argument %q must not be null", k)
		}
	}
	return fields, nil
}

func decodeNonEmptyString(raw json.RawMessage, name string) (string, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("argument %q must not be empty", name)
	}
	return s, nil
}

func decodeIntegral(raw json.RawMessage, name string, minVal, maxVal int) (int, error) {
	trimmed := trimJSONWhitespace(raw)
	n, err := iepnb.ParseExactJSONInt64(trimmed)
	if err != nil {
		return 0, fmt.Errorf("argument %q must be an integer", name)
	}
	if n < int64(minVal) || n > int64(maxVal) {
		return 0, fmt.Errorf("argument %q must be an integer between %d and %d", name, minVal, maxVal)
	}
	return int(n), nil
}

func decodeRawJSONNumberToken(raw json.RawMessage, name string) (string, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return "", fmt.Errorf("argument %q must be a finite number", name)
	}
	c := trimmed[0]
	if !((c >= '0' && c <= '9') || c == '-') {
		return "", fmt.Errorf("argument %q must be a finite number", name)
	}
	return string(trimmed), nil
}

func decodeRequiredCoords(fields map[string]json.RawMessage) (float64, float64, error) {
	rawLat, okLat := fields["lat"]
	if !okLat {
		return 0, 0, errors.New("lat is required")
	}
	latTok, err := decodeRawJSONNumberToken(rawLat, "lat")
	if err != nil {
		return 0, 0, err
	}
	rawLon, okLon := fields["lon"]
	if !okLon {
		return 0, 0, errors.New("lon is required")
	}
	lonTok, err := decodeRawJSONNumberToken(rawLon, "lon")
	if err != nil {
		return 0, 0, err
	}
	return iepnb.ParseExactSpainCoords(latTok, lonTok)
}

func invalidParamsError(id json.RawMessage, msg string) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid arguments: " + msg}}
}

// toolJSONResponse encodes compact JSON (no pretty-print inflation) inside the MCP text content envelope.
func toolJSONResponse(id json.RawMessage, payload any, isError bool) rpcResponse {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32603, Message: "failed to encode tool response"}}
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: toolCallResult{
			Content: []toolContent{{Type: "text", Text: strings.TrimRight(buf.String(), "\n")}},
			IsError: isError,
		},
	}
}

func mapDomainError(id json.RawMessage, err error) rpcResponse {
	var valErr *iepnb.ValidationError
	if errors.As(err, &valErr) {
		return invalidParamsError(id, valErr.Message)
	}
	var nfErr *iepnb.NotFoundError
	if errors.As(err, &nfErr) {
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":    "not_found",
				"message": nfErr.Message,
			},
		}, true)
	}
	var upErr *iepnb.UpstreamError
	if errors.As(err, &upErr) {
		code := "upstream_error"
		if upErr.Blocked {
			code = "rate_limited"
		}
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":        code,
				"message":     upErr.Error(),
				"status_code": upErr.StatusCode,
				"retry_after": upErr.RetryAfter,
			},
		}, true)
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":    "timeout",
				"message": "upstream request timed out",
			},
		}, true)
	}
	return toolJSONResponse(id, map[string]any{
		"error": map[string]any{
			"code":    "internal_error",
			"message": err.Error(),
		},
	}, true)
}

func handleToolCall(ctx context.Context, client *iepnb.Client, id json.RawMessage, rawParams json.RawMessage) rpcResponse {
	trimmed := trimJSONWhitespace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: expected JSON object"}}
	}
	topFields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
	}
	for k, v := range topFields {
		switch k {
		case "name", "arguments":
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
			}
		default:
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("invalid tools/call params: unknown field %q", k)}}
		}
	}
	rawName, okName := topFields["name"]
	var toolName string
	if !okName || len(trimJSONWhitespace(rawName)) == 0 || trimJSONWhitespace(rawName)[0] != '"' || json.Unmarshal(rawName, &toolName) != nil || strings.TrimSpace(toolName) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: name must be a non-empty string"}}
	}
	rawArgs := topFields["arguments"]

	switch toolName {
	case "natura2000_list_layers":
		if _, err := parseStrictArgs(rawArgs, map[string]bool{}); err != nil {
			return invalidParamsError(id, err.Error())
		}
		return toolJSONResponse(id, client.ListLayers(), false)

	case "natura2000_check_point":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{
			"lat": true, "lon": true, "tolerance_m": true, "limit": true,
		})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		lat, lon, err := decodeRequiredCoords(fields)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts := iepnb.CheckPointOptions{
			Lat:        lat,
			Lon:        lon,
			ToleranceM: iepnb.DefaultCheckToleranceM,
			Limit:      iepnb.DefaultCheckLimit,
		}
		if r, ok := fields["tolerance_m"]; ok {
			opts.ToleranceM, err = decodeIntegral(r, "tolerance_m", iepnb.MinCheckToleranceM, iepnb.MaxCheckToleranceM)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["limit"]; ok {
			opts.Limit, err = decodeIntegral(r, "limit", 1, iepnb.MaxCheckLimit)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if err := iepnb.ValidateCheckPointOptions(opts); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.CheckPoint(ctx, opts)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, res, false)

	case "natura2000_search_rn2000":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{
			"query": true, "type": true, "scope": true, "limit": true,
		})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts := iepnb.SearchRN2000Options{Limit: iepnb.DefaultSearchLimit}
		if r, ok := fields["query"]; ok {
			opts.Query, err = decodeNonEmptyString(r, "query")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["type"]; ok {
			opts.Type, err = decodeNonEmptyString(r, "type")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["scope"]; ok {
			opts.Scope, err = decodeNonEmptyString(r, "scope")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["limit"]; ok {
			opts.Limit, err = decodeIntegral(r, "limit", 1, iepnb.MaxSearchLimit)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if _, err := iepnb.ValidateSearchRN2000Options(opts); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.SearchRN2000(ctx, opts)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, res, false)

	case "natura2000_search_enp":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{
			"query": true, "designation": true, "scope": true, "limit": true,
		})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts := iepnb.SearchENPOptions{Limit: iepnb.DefaultSearchLimit}
		if r, ok := fields["query"]; ok {
			opts.Query, err = decodeNonEmptyString(r, "query")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["designation"]; ok {
			opts.Designation, err = decodeNonEmptyString(r, "designation")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["scope"]; ok {
			opts.Scope, err = decodeNonEmptyString(r, "scope")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["limit"]; ok {
			opts.Limit, err = decodeIntegral(r, "limit", 1, iepnb.MaxSearchLimit)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if _, err := iepnb.ValidateSearchENPOptions(opts); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.SearchENP(ctx, opts)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, res, false)

	case "natura2000_get_site":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{
			"code": true, "dataset": true,
		})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		rawCode, okCode := fields["code"]
		if !okCode {
			return invalidParamsError(id, "code is required")
		}
		code, err := decodeNonEmptyString(rawCode, "code")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts := iepnb.SiteLookupOptions{Code: code, Dataset: "all"}
		if r, ok := fields["dataset"]; ok {
			opts.Dataset, err = decodeNonEmptyString(r, "dataset")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if _, err := iepnb.ValidateSiteLookupOptions(opts); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.GetSite(ctx, opts)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, res, false)

	default:
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", toolName)}}
	}
}
