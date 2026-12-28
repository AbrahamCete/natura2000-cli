package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/natura2000-cli/internal/forestry"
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
	defaultRateInterval         = 100 * time.Millisecond
	defaultRateBurst            = 2
	defaultMaxThrottleWait      = 5 * time.Second
	defaultBlockedCooldown      = 5 * time.Second
	maxUpstreamCooldown         = 60 * time.Second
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
	rateInterval         time.Duration
	rateBurst            int
	maxThrottleWait      time.Duration
}

func defaultServeOptions() serveOptions {
	return serveOptions{
		toolTimeout:          defaultToolTimeout,
		eofDrainTimeout:      eofDrainTimeout,
		writeShutdownTimeout: defaultWriteShutdownTimeout,
		maxResponseFrame:     maxFrameBytes,
		rateInterval:         defaultRateInterval,
		rateBurst:            defaultRateBurst,
		maxThrottleWait:      defaultMaxThrottleWait,
	}
}

type toolRateLimiter struct {
	mu              sync.Mutex
	interval        time.Duration
	burst           int
	maxThrottleWait time.Duration
	nextSlot        time.Time
	cooldownUntil   time.Time
}

func newToolRateLimiter(interval time.Duration, burst int, maxThrottleWait time.Duration) *toolRateLimiter {
	if interval <= 0 {
		interval = defaultRateInterval
	}
	if burst < 1 {
		burst = defaultRateBurst
	}
	if maxThrottleWait <= 0 {
		maxThrottleWait = defaultMaxThrottleWait
	}
	return &toolRateLimiter{
		interval:        interval,
		burst:           burst,
		maxThrottleWait: maxThrottleWait,
	}
}

func (rl *toolRateLimiter) wait(ctx context.Context) error {
	for {
		now := time.Now()
		rl.mu.Lock()
		if now.Before(rl.cooldownUntil) {
			rem := rl.cooldownUntil.Sub(now)
			dl, hasDL := ctx.Deadline()
			if rem > rl.maxThrottleWait || (hasDL && now.Add(rem).After(dl)) {
				secs := int(math.Ceil(rem.Seconds()))
				if secs < 1 {
					secs = 1
				}
				rl.mu.Unlock()
				return &iepnb.UpstreamError{
					StatusCode: http.StatusTooManyRequests,
					Blocked:    true,
					RetryAfter: strconv.Itoa(secs),
					Message:    "upstream rate-limit cooldown active; retry after cooldown expires",
				}
			}
			rl.mu.Unlock()
			timer := time.NewTimer(rem)
			select {
			case <-timer.C:
				continue
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}

		// Token-bucket pacing: allow burst slots immediately, then pace by rl.interval.
		floor := now.Add(-time.Duration(rl.burst-1) * rl.interval)
		if rl.nextSlot.Before(floor) {
			rl.nextSlot = floor
		}
		var waitDur time.Duration
		if rl.nextSlot.After(now) {
			waitDur = rl.nextSlot.Sub(now)
		}
		rl.nextSlot = rl.nextSlot.Add(rl.interval)
		rl.mu.Unlock()

		if waitDur <= 0 {
			return nil
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (rl *toolRateLimiter) recordUpstreamError(err error) {
	var upErr *iepnb.UpstreamError
	if !errors.As(err, &upErr) || !upErr.Blocked {
		return
	}
	cooldown := parseCooldownDuration(upErr.RetryAfter, time.Now())
	until := time.Now().Add(cooldown)
	rl.mu.Lock()
	if until.After(rl.cooldownUntil) {
		rl.cooldownUntil = until
	}
	rl.mu.Unlock()
}

func parseCooldownDuration(retryAfter string, now time.Time) time.Duration {
	ra := strings.TrimSpace(retryAfter)
	if ra == "" {
		return defaultBlockedCooldown
	}
	if secs, err := strconv.ParseInt(ra, 10, 64); err == nil {
		if secs <= 0 {
			return defaultBlockedCooldown
		}
		d := time.Duration(secs) * time.Second
		if d > maxUpstreamCooldown {
			return maxUpstreamCooldown
		}
		return d
	}
	if t, err := http.ParseTime(ra); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return defaultBlockedCooldown
		}
		if d > maxUpstreamCooldown {
			return maxUpstreamCooldown
		}
		return d
	}
	return defaultBlockedCooldown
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
	mu            sync.Mutex
	items         []writeItem
	queuedBytes   int
	maxItemBytes  int
	maxQueueBytes int
	closed        bool
	hasItem       chan struct{}
	hasSpace      chan struct{}
}

func newBoundedWriterQueue() *boundedWriterQueue {
	return newBoundedWriterQueueWithLimits(maxFrameBytes, maxWriterQueueBytes)
}

func newBoundedWriterQueueWithLimits(maxItemBytes, maxQueueBytes int) *boundedWriterQueue {
	if maxItemBytes <= 0 {
		maxItemBytes = maxFrameBytes
	}
	if maxQueueBytes <= 0 {
		maxQueueBytes = maxWriterQueueBytes
	}
	return &boundedWriterQueue{
		maxItemBytes:  maxItemBytes,
		maxQueueBytes: maxQueueBytes,
		hasItem:       make(chan struct{}, 1),
		hasSpace:      make(chan struct{}, 1),
	}
}

func (q *boundedWriterQueue) tryPush(item writeItem) (admitted bool, closed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false, true
	}
	sz := len(item.payload)
	if sz > q.maxItemBytes || sz > q.maxQueueBytes {
		return false, false
	}
	if len(q.items) < writerQueueCapacity && q.queuedBytes+sz <= q.maxQueueBytes {
		q.items = append(q.items, item)
		q.queuedBytes += sz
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

	outQ := newBoundedWriterQueueWithLimits(opts.maxResponseFrame, maxWriterQueueBytes)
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

	encodeRawFrame := func(resp rpcResponse) ([]byte, error) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(resp); err != nil {
			return nil, err
		}
		return escapeJSONDisplayControls(buf.Bytes()), nil
	}

	maxAllowedFrame := opts.maxResponseFrame
	if maxAllowedFrame > maxWriterQueueBytes {
		maxAllowedFrame = maxWriterQueueBytes
	}

	encodeResponse := func(resp rpcResponse) ([]byte, error) {
		payload, err := encodeRawFrame(resp)
		if err != nil {
			return nil, err
		}
		if len(payload) <= maxAllowedFrame {
			return payload, nil
		}

		// Method-appropriate fallback: tool results collapse to a compact isError tool payload;
		// non-tool protocol replies collapse to a compact JSON-RPC -32603 error.
		var fallback rpcResponse
		if _, isTool := resp.Result.(toolCallResult); isTool {
			fallback = toolJSONResponse(resp.ID, map[string]any{
				"error": map[string]any{
					"code":    "response_too_large",
					"message": fmt.Sprintf("tool response exceeded %d-byte frame limit; reduce limit or narrow filters", maxAllowedFrame),
				},
			}, true)
		} else {
			fallback = rpcResponse{
				JSONRPC: "2.0",
				ID:      resp.ID,
				Error:   &rpcError{Code: -32603, Message: fmt.Sprintf("internal error: response exceeded %d-byte frame limit", maxAllowedFrame)},
			}
		}
		payload, err = encodeRawFrame(fallback)
		if err != nil {
			return nil, err
		}
		if len(payload) <= maxAllowedFrame {
			return payload, nil
		}

		// If even the fallback exceeded maxAllowedFrame (e.g. due to a large echoed ID),
		// emit a small uncorrelated protocol error and verify its final wire size.
		uncorr := rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32603, Message: "internal error: response exceeded frame size limit"},
		}
		payload, err = encodeRawFrame(uncorr)
		if err != nil {
			return nil, err
		}
		if len(payload) > maxAllowedFrame {
			return nil, fmt.Errorf("response frame (%d bytes) exceeds maximum limit (%d bytes)", len(payload), maxAllowedFrame)
		}
		return payload, nil
	}

	sendWithCallback := func(resp rpcResponse, onDone func()) (enqueued bool, err error) {
		if werr := getWriteErr(); werr != nil {
			return false, werr
		}
		payload, err := encodeResponse(resp)
		if err != nil {
			setWriteErr(err)
			sessionCancel()
			return false, err
		}
		if len(payload) > outQ.maxItemBytes || len(payload) > outQ.maxQueueBytes {
			ovErr := fmt.Errorf("response frame (%d bytes) exceeds writer queue limit", len(payload))
			setWriteErr(ovErr)
			sessionCancel()
			return false, ovErr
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
				var timeoutErr error
				if eofObserved {
					timeoutErr = errors.New("timed out draining stdout on EOF")
				} else {
					timeoutErr = errors.New("timed out waiting for stdout backpressure")
				}
				// Record the delivery failure BEFORE canceling the session so shutdown
				// never mistakes lost output for a clean exit.
				setWriteErr(timeoutErr)
				sessionCancel()
				if werr := getWriteErr(); werr != nil {
					return false, werr
				}
				return false, timeoutErr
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
	activeToolCalls := 0
	var tokenSeq atomic.Uint64
	sem := make(chan struct{}, maxConcurrentToolCalls)
	limiter := newToolRateLimiter(opts.rateInterval, opts.rateBurst, opts.maxThrottleWait)
	var wg sync.WaitGroup
	initialized := false
	ready := false

	reserveReplyID := func(idKey string) (tok uint64, release func(), dup bool) {
		tok = tokenSeq.Add(1)
		inflightMu.Lock()
		if _, exists := inflight[idKey]; exists {
			inflightMu.Unlock()
			return 0, nil, true
		}
		inflight[idKey] = inflightEntry{token: tok}
		inflightMu.Unlock()
		var once sync.Once
		release = func() {
			once.Do(func() {
				inflightMu.Lock()
				if cur, exists := inflight[idKey]; exists && cur.token == tok {
					delete(inflight, idKey)
				}
				inflightMu.Unlock()
			})
		}
		return tok, release, false
	}

	sendCorrelated := func(resp rpcResponse, release func()) error {
		enq, err := sendWithCallback(resp, release)
		if !enq && release != nil {
			release()
		}
		return err
	}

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
				if werr := getWriteErr(); werr != nil {
					return werr
				}
				if ctx.Err() != nil {
					return nil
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

	minReplyOverhead := 256
	if maxAllowedFrame <= 512 {
		minReplyOverhead = maxAllowedFrame / 2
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
			if _, vErr := validateRequestJSON(trimmed); shape.dupErr == nil && !shape.hasResultOrError && vErr == nil {
				var jrpc, method string
				if rawJrpc, ok := raw["jsonrpc"]; ok && json.Unmarshal(rawJrpc, &jrpc) == nil && jrpc == "2.0" {
					if rawMethod, ok := raw["method"]; ok && json.Unmarshal(rawMethod, &method) == nil {
						switch method {
						case "notifications/initialized":
							if initialized {
								if p, hasP := raw["params"]; !hasP || validateEmptyObjectParams(p) == nil {
									ready = true
								}
							}
						case "notifications/cancelled":
							if p, ok := raw["params"]; ok {
								if key, ok := parseCancelledNotificationParams(p); ok {
									inflightMu.Lock()
									if entry, exists := inflight[key]; exists && entry.cancel != nil && entry.clientCanceled != nil {
										entry.clientCanceled.Store(true)
										entry.cancel()
									}
									inflightMu.Unlock()
								}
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

		// Pre-dispatch output budget check for the fully escaped wire representation of ID.
		// Short-circuits immediately once budget is exceeded without allocating the escaped ID.
		if escapedJSONWireLenExceeds(trimJSONWhitespace(idRaw), maxAllowedFrame-minReplyOverhead) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: request id exceeds response frame budget"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		// Validate the entire raw request (root keys, extensions, params) in a single pass with
		// one depth origin (root = 1) and one global token budget before dispatching or doing I/O.
		valTopKey, valErr := validateRequestJSON(trimmed)
		if valErr != nil && valTopKey != "params" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + valErr.Error()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		// Reserve EVERY valid correlated reply ID (both tool and non-tool, successes and errors)
		// until stdout write completion or terminal drop. Never emit a correlated error for an active ID.
		tok, releaseReply, dupInflight := reserveReplyID(idKey)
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
			if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: request must not contain result or error fields"}}, releaseReply); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		if valErr != nil && valTopKey == "params" {
			if serr := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid params: " + valErr.Error()}}, releaseReply); serr != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return serr
			}
			continue
		}

		params, hasParams := raw["params"]

		switch method {
		case "initialize":
			if initialized {
				if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server already initialized"}}, releaseReply); err != nil {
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
			if err := sendCorrelated(resp, releaseReply); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "ping":
			if hasParams {
				if err := validateEmptyObjectParams(params); err != nil {
					if serr := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid ping params: " + err.Error()}}, releaseReply); serr != nil {
						if werr := shutdown(0); werr != nil {
							return werr
						}
						return serr
					}
					continue
				}
			}
			if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{}}, releaseReply); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "tools/list":
			if !initialized {
				if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}, releaseReply); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if !ready {
				if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server awaiting notifications/initialized"}}, releaseReply); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if hasParams {
				if err := validateToolsListParams(params); err != nil {
					if serr := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/list params: " + err.Error()}}, releaseReply); serr != nil {
						if werr := shutdown(0); werr != nil {
							return werr
						}
						return serr
					}
					continue
				}
			}
			if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{"tools": listTools()}}, releaseReply); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "tools/call":
			if !initialized {
				if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}, releaseReply); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if !ready {
				if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server awaiting notifications/initialized"}}, releaseReply); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if !hasParams {
				if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: missing params"}}, releaseReply); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}

			reqCtx, cancel := context.WithTimeout(sessionCtx, opts.toolTimeout)
			clientCanceled := &atomic.Bool{}

			inflightMu.Lock()
			if activeToolCalls >= maxInflightToolCalls {
				inflightMu.Unlock()
				cancel()
				if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32000, Message: "server busy: too many concurrent tool calls"}}, releaseReply); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			activeToolCalls++
			inflight[idKey] = inflightEntry{token: tok, cancel: cancel, clientCanceled: clientCanceled}
			inflightMu.Unlock()

			idCopy := append(json.RawMessage(nil), idRaw...)
			paramsCopy := append(json.RawMessage(nil), params...)

			wg.Add(1)
			go func() {
				defer wg.Done()
				handedToWriter := false
				defer func() {
					inflightMu.Lock()
					activeToolCalls--
					inflightMu.Unlock()
					cancel()
					if !handedToWriter {
						releaseReply()
					}
				}()

				deliver := func(r rpcResponse) {
					enq, sendErr := sendWithCallback(r, releaseReply)
					if enq {
						handedToWriter = true
						return
					}
					if sendErr != nil && !clientCanceled.Load() && ctx.Err() == nil {
						setWriteErr(sendErr)
						sessionCancel()
					}
				}

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-reqCtx.Done():
					if !clientCanceled.Load() && sessionCtx.Err() == nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
						deliver(toolJSONResponse(idCopy, map[string]any{
							"error": map[string]any{
								"code":    "timeout",
								"message": "tool call timed out waiting for execution slot",
							},
						}, true))
					}
					return
				}

				resp := handleToolCall(reqCtx, client, limiter, idCopy, paramsCopy)
				if clientCanceled.Load() || sessionCtx.Err() != nil {
					return
				}
				if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
					deliver(toolJSONResponse(idCopy, map[string]any{
						"error": map[string]any{
							"code":    "timeout",
							"message": "tool call timed out",
						},
					}, true))
					return
				}
				if reqCtx.Err() != nil {
					return
				}
				deliver(resp)
			}()

		default:
			if err := sendCorrelated(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", method)}}, releaseReply); err != nil {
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

const hexDigitsLower = "0123456789abcdef"

// escapedJSONWireLenExceeds reports whether escapeJSONDisplayControls(raw) would exceed limit bytes,
// short-circuiting immediately without allocating the escaped buffer.
func escapedJSONWireLenExceeds(raw []byte, limit int) bool {
	if limit < 0 {
		return true
	}
	total := 0
	for i := 0; i < len(raw); {
		b := raw[i]
		if b < 0x7f {
			total++
			if total > limit {
				return true
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(raw[i:])
		if shouldEscapeDisplayRune(r) {
			total += 6
		} else {
			total += size
		}
		if total > limit {
			return true
		}
		i += size
	}
	return false
}

func escapeJSONDisplayControls(raw []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	var esc [6]byte
	esc[0] = '\\'
	esc[1] = 'u'
	for i := 0; i < len(raw); {
		b := raw[i]
		if b < 0x7f {
			out.WriteByte(b)
			i++
			continue
		}
		r, size := utf8.DecodeRune(raw[i:])
		if shouldEscapeDisplayRune(r) {
			esc[2] = hexDigitsLower[(r>>12)&0xf]
			esc[3] = hexDigitsLower[(r>>8)&0xf]
			esc[4] = hexDigitsLower[(r>>4)&0xf]
			esc[5] = hexDigitsLower[r&0xf]
			out.Write(esc[:])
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

// validateRequestJSON validates an entire raw JSON-RPC object in a single zero-copy pass:
// checks unpaired UTF-16 surrogates on EVERY key and value (including root keys), enforces ONE
// container depth origin (root '{' = 1, max 64), ONE global token budget (500,000), and recursive
// duplicate-key rejection. Returns the top-level key where a violation occurred ("" for root keys).
func validateRequestJSON(trimmed []byte) (string, error) {
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", errors.New("expected JSON object")
	}
	type frame struct {
		isObject  bool
		expectKey bool
		seen      map[string]struct{}
	}
	var stack []frame
	tokens := 0
	currentTopKey := ""

	for i := 0; i < len(trimmed); {
		c := trimmed[i]
		if isJSONWhitespace(c) || c == ',' || c == ':' {
			i++
			continue
		}

		tokens++
		if tokens > maxJSONValidationTokens {
			return currentTopKey, errors.New("JSON token budget exceeded")
		}

		switch c {
		case '{':
			if len(stack) > 0 && stack[len(stack)-1].isObject {
				if stack[len(stack)-1].expectKey {
					return currentTopKey, errors.New("expected string key")
				}
				stack[len(stack)-1].expectKey = true
			}
			if len(stack)+1 > maxJSONValidationDepth {
				return currentTopKey, errors.New("JSON nesting depth exceeded")
			}
			stack = append(stack, frame{isObject: true, expectKey: true, seen: make(map[string]struct{}, 4)})
			i++

		case '[':
			if len(stack) > 0 && stack[len(stack)-1].isObject {
				if stack[len(stack)-1].expectKey {
					return currentTopKey, errors.New("expected string key")
				}
				stack[len(stack)-1].expectKey = true
			}
			if len(stack)+1 > maxJSONValidationDepth {
				return currentTopKey, errors.New("JSON nesting depth exceeded")
			}
			stack = append(stack, frame{isObject: false})
			i++

		case '}':
			if len(stack) == 0 || !stack[len(stack)-1].isObject || !stack[len(stack)-1].expectKey {
				return currentTopKey, errors.New("unexpected closing brace")
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 1 {
				currentTopKey = ""
			}
			i++

		case ']':
			if len(stack) == 0 || stack[len(stack)-1].isObject {
				return currentTopKey, errors.New("unexpected closing bracket")
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 1 {
				currentTopKey = ""
			}
			i++

		case '"':
			start := i
			i++
			hasEscape := false
			for i < len(trimmed) {
				ch := trimmed[i]
				if ch == '\\' {
					hasEscape = true
					i += 2
					continue
				}
				if ch == '"' {
					i++
					break
				}
				i++
			}
			rawStr := trimmed[start:i]
			if hasEscape && hasUnpairedUTF16Surrogate(rawStr) {
				if len(stack) == 1 && stack[0].expectKey {
					return "", errors.New("invalid UTF-16 surrogate escape")
				}
				return currentTopKey, errors.New("invalid UTF-16 surrogate escape")
			}
			if len(stack) > 0 && stack[len(stack)-1].isObject {
				top := &stack[len(stack)-1]
				if top.expectKey {
					var key string
					if !hasEscape {
						key = string(rawStr[1 : len(rawStr)-1])
					} else if err := json.Unmarshal(rawStr, &key); err != nil {
						return "", errors.New("invalid JSON string key")
					}
					if _, dup := top.seen[key]; dup {
						if len(stack) == 1 {
							return "", fmt.Errorf("duplicate key %q", key)
						}
						return currentTopKey, fmt.Errorf("duplicate key %q", key)
					}
					top.seen[key] = struct{}{}
					top.expectKey = false
					if len(stack) == 1 {
						currentTopKey = key
					}
				} else {
					top.expectKey = true
					if len(stack) == 1 {
						currentTopKey = ""
					}
				}
			}

		default:
			// Number, true, false, or null scalar.
			for i < len(trimmed) {
				ch := trimmed[i]
				if isJSONWhitespace(ch) || ch == ',' || ch == '}' || ch == ']' || ch == ':' {
					break
				}
				i++
			}
			if len(stack) > 0 && stack[len(stack)-1].isObject {
				top := &stack[len(stack)-1]
				if top.expectKey {
					return currentTopKey, errors.New("expected string key")
				}
				top.expectKey = true
				if len(stack) == 1 {
					currentTopKey = ""
				}
			}
		}
	}

	if len(stack) != 0 || tokens == 0 {
		return "", errors.New("incomplete JSON object")
	}
	return "", nil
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
			expFields, err := parseObjectNoDuplicateKeys(tv)
			if err != nil {
				return err
			}
			for ek, ev := range expFields {
				tev := trimJSONWhitespace(ev)
				if len(tev) == 0 || tev[0] != '{' {
					return fmt.Errorf("capabilities.experimental.%s must be a JSON object", ek)
				}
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
	if rt, ok := clientFields["title"]; ok {
		var clientTitle string
		trt := trimJSONWhitespace(rt)
		if len(trt) == 0 || trt[0] != '"' || json.Unmarshal(trt, &clientTitle) != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.title must be a string"}}, false
		}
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
	return append([]toolDefinition{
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
			Description: "List the 2 verified MITECO IEPNB GeoServer WFS 2.0.0 protected-area layers (RN2000:rn2000_2024 and ENP:enp_2024, CC-BY 4.0) and, under forestry, the 7 forest, drove-road, wetland, designation, and IFN4 layers with their coverage, without making network requests.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{},
			},
			Annotations: ro,
		},
	}, forestryToolDefinitions(ro)...)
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

func decodeSchemaString(raw json.RawMessage, name string, minRunes, maxRunes int) (string, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	rc := utf8.RuneCountInString(s)
	if rc < minRunes || rc > maxRunes {
		return "", fmt.Errorf("argument %q length must be between %d and %d characters", name, minRunes, maxRunes)
	}
	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("argument %q must not be empty", name)
	}
	return s, nil
}

func decodeSchemaEnum(raw json.RawMessage, name string, allowed []string) (string, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	for _, a := range allowed {
		if s == a {
			return s, nil
		}
	}
	return "", fmt.Errorf("argument %q must be one of %s", name, strings.Join(allowed, ", "))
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

// toolJSONResponse encodes compact JSON (no pretty-print inflation) inside the MCP text content envelope,
// escaping C1/BiDi display controls inside the inner JSON text too so single-level decoding never exposes
// raw display controls while preserving exact values on second-level JSON decoding.
func toolJSONResponse(id json.RawMessage, payload any, isError bool) rpcResponse {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32603, Message: "failed to encode tool response"}}
	}
	inner := escapeJSONDisplayControls(bytes.TrimRight(buf.Bytes(), "\n"))
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: toolCallResult{
			Content: []toolContent{{Type: "text", Text: string(inner)}},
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

func handleToolCall(ctx context.Context, client *iepnb.Client, limiter *toolRateLimiter, id json.RawMessage, rawParams json.RawMessage) rpcResponse {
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

	paceNetwork := func() error {
		if limiter == nil {
			return nil
		}
		return limiter.wait(ctx)
	}

	switch toolName {
	case "natura2000_list_layers":
		if _, err := parseStrictArgs(rawArgs, map[string]bool{}); err != nil {
			return invalidParamsError(id, err.Error())
		}
		return toolJSONResponse(id, forestry.New(client).Catalog(), false)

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
		if err := paceNetwork(); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.CheckPoint(ctx, opts)
		if err != nil {
			if limiter != nil {
				limiter.recordUpstreamError(err)
			}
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
			opts.Query, err = decodeSchemaString(r, "query", 1, 100)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["type"]; ok {
			opts.Type, err = decodeSchemaEnum(r, "type", iepnb.ValidRN2000Types)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["scope"]; ok {
			opts.Scope, err = decodeSchemaEnum(r, "scope", iepnb.ValidScopes)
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
		if err := paceNetwork(); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.SearchRN2000(ctx, opts)
		if err != nil {
			if limiter != nil {
				limiter.recordUpstreamError(err)
			}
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
			opts.Query, err = decodeSchemaString(r, "query", 1, 100)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["designation"]; ok {
			opts.Designation, err = decodeSchemaString(r, "designation", 1, 100)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if r, ok := fields["scope"]; ok {
			opts.Scope, err = decodeSchemaEnum(r, "scope", iepnb.ValidScopes)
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
		if err := paceNetwork(); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.SearchENP(ctx, opts)
		if err != nil {
			if limiter != nil {
				limiter.recordUpstreamError(err)
			}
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
		code, err := decodeSchemaString(rawCode, "code", 2, 32)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		opts := iepnb.SiteLookupOptions{Code: code, Dataset: "all"}
		if r, ok := fields["dataset"]; ok {
			opts.Dataset, err = decodeSchemaEnum(r, "dataset", iepnb.ValidDatasets)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		if _, err := iepnb.ValidateSiteLookupOptions(opts); err != nil {
			return mapDomainError(id, err)
		}
		if err := paceNetwork(); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.GetSite(ctx, opts)
		if err != nil {
			if limiter != nil {
				limiter.recordUpstreamError(err)
			}
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, res, false)

	default:
		if resp, ok := callForestryTool(ctx, client, limiter, id, toolName, rawArgs); ok {
			return resp
		}
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", toolName)}}
	}
}
