package iepnb

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// DefaultBaseURL is the official MITECO IEPNB GeoServer origin hosting /geoserver/RN2000/wfs and /geoserver/ENP/wfs.
	DefaultBaseURL = "https://iepnb.gob.es"

	defaultHTTPTimeout       = 25 * time.Second
	defaultRetryDelay        = 400 * time.Millisecond
	maxRetryAfterSecs        = 5
	maxRetryAfterDelay       = time.Duration(maxRetryAfterSecs) * time.Second
	maxRedirects             = 4
	defaultMaxResponseBytes  = 16 << 20 // 16 MiB decompressed response cap
	maxExceptionBodyBytes    = 64 << 10 // 64 KiB cap when parsing XML ExceptionReport
	maxExceptionMessages     = 3
	maxExceptionMessageRunes = 160
	maxExceptionTotalRunes   = 240
	userAgent                = "natura2000-cli/0.2 (+https://github.com/AbrahamCete/natura2000-cli)"
)

var (
	redactURLRe          = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://(?:[^\s"<>']|'[^']*')+`)
	redactSchemeRelURLRe = regexp.MustCompile(`(^|[\s(\["'])(//[a-zA-Z0-9.-]+(?::\d+)?(?:/(?:[^\s"<>']|'[^']*')*|\?(?:[^\s"<>']|'[^']*')*)?)`)
	redactCredRe         = regexp.MustCompile(`[^\s:@/"'<>]+:[^\s@/"'<>]+@[^\s/"'<>]+`)
	redactFilterRe       = regexp.MustCompile(`(?i)\b(cql_filter|filter)\s*=\s*(?:'[^']*'|"[^"]*"|[^\s&;<>]+)`)
	redactBBoxRe         = regexp.MustCompile(`(?i)\bbbox\s*=\s*[^\s&;"'<>]+`)
	redactSecretRe       = regexp.MustCompile(`(?i)\b(token|api[_-]?key|key|secret|password|passwd|auth|bearer|signature|session|cookie)\s*=\s*(?:'[^']*'|"[^"]*"|[^\s&;,"'<>]+)`)
	redactQueryRe        = regexp.MustCompile(`\?(?:[^\s"<>']|'[^']*')*=(?:[^\s"<>']|'[^']*')*`)
)

type nonRetryableError struct {
	err error
}

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithBaseURL overrides the upstream IEPNB origin URL (must be validated via ValidateLoopbackBaseURL when from env).
func WithBaseURL(raw string) ClientOption {
	return func(c *Client) {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		if u, err := url.Parse(trimmed); err == nil && isLoopbackHost(u.Hostname()) {
			c.baseURL = canonicalizeURLOrigin(u)
			c.loopbackOverride = true
		} else {
			c.baseURL = trimmed
		}
	}
}

// WithHTTPClient injects a custom *http.Client (tests/custom transport).
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithRetryDelay overrides the transient retry backoff (0 disables sleep in tests).
func WithRetryDelay(d time.Duration) ClientOption {
	return func(c *Client) {
		if d >= 0 {
			c.retryDelay = d
		}
	}
}

// WithNowFunc overrides the clock for deterministic tests.
func WithNowFunc(fn func() time.Time) ClientOption {
	return func(c *Client) {
		if fn != nil {
			c.nowFunc = fn
		}
	}
}

func withMaxResponseBytes(limit int64) ClientOption {
	return func(c *Client) {
		if limit > 0 {
			c.maxResponseBytes = limit
		}
	}
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func canonicalizeURLOrigin(u *url.URL) string {
	cloned := *u
	cloned.Scheme = strings.ToLower(cloned.Scheme)
	host := strings.ToLower(cloned.Hostname())
	port := cloned.Port()
	if strings.Contains(host, ":") {
		if port != "" {
			cloned.Host = "[" + host + "]:" + port
		} else {
			cloned.Host = "[" + host + "]"
		}
	} else {
		if port != "" {
			cloned.Host = host + ":" + port
		} else {
			cloned.Host = host
		}
	}
	return strings.TrimRight(cloned.String(), "/")
}

// ValidateLoopbackBaseURL strictly validates a NATURA2000_BASE_URL override for local testing only.
// Rejects empty/whitespace values, non-loopback hosts, Unicode lookalikes, unbracketed IPv6 authorities,
// userinfo, queries, ForceQuery, fragments, zone IDs, and empty/invalid ports.
func ValidateLoopbackBaseURL(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL contains invalid UTF-8"}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL must not be empty"}
	}
	if strings.Contains(trimmed, "#") {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL must not contain a fragment"}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL is not a valid URL"}
	}
	if !equalFoldASCII(u.Scheme, "http") && !equalFoldASCII(u.Scheme, "https") {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL must use http or https"}
	}
	if u.User != nil {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL must not include credentials"}
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL must not include query parameters"}
	}
	if u.Fragment != "" {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL must not include a fragment"}
	}
	if u.Host == "" {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL must include a loopback host"}
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL must not contain an empty port"}
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL IPv6 addresses must be enclosed in brackets"}
	}
	host := u.Hostname()
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", &ValidationError{Message: "NATURA2000_BASE_URL has an invalid port"}
		}
	}
	if !isLoopbackHost(host) {
		return "", &ValidationError{Message: "NATURA2000_BASE_URL is restricted to loopback hosts (localhost or loopback IP)"}
	}
	return canonicalizeURLOrigin(u), nil
}

func isLoopbackHost(host string) bool {
	if equalFoldASCII(host, "localhost") {
		return true
	}
	if strings.Contains(host, "%") {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// makeLoopbackDialContext resolves host and dials ONLY loopback IPs.
func makeLoopbackDialContext() func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback override target address is invalid"}}
		}
		if !isLoopbackHost(host) {
			return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback override refused non-loopback dial host"}}
		}
		if ip := net.ParseIP(host); ip != nil {
			if !ip.IsLoopback() {
				return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback override refused non-loopback IP"}}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, &UpstreamError{Message: "failed to resolve loopback override host"}
		}
		var lastErr error
		for _, ipAddr := range ips {
			if !ipAddr.IP.IsLoopback() {
				return nil, &nonRetryableError{err: &UpstreamError{Message: "loopback override resolved to non-loopback IP (blocked)"}}
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, &UpstreamError{Message: "failed to connect to loopback override host"}
	}
}

// Client is a hardened read-only HTTP client for MITECO IEPNB GeoServer WFS 2.0.0.
type Client struct {
	baseURL          string
	loopbackOverride bool
	httpClient       *http.Client
	retryDelay       time.Duration
	nowFunc          func() time.Time
	maxResponseBytes int64
	explain          ExceptionParser // nil selects the built-in XML ExceptionReport parser
}

// ExceptionParser extracts a redacted message from an OWS exception body (XML or JSON). It
// reports false when the body is not an exception report.
type ExceptionParser func(body []byte) (string, bool)

// pinHTTP1 offers only HTTP/1.1 through ALPN. IEPNB negotiates no other protocol, so this keeps
// one tested transport path if that ever changes.
func pinHTTP1(tr *http.Transport) {
	cfg := &tls.Config{}
	if tr.TLSClientConfig != nil {
		cfg = tr.TLSClientConfig.Clone()
	}
	cfg.NextProtos = []string{"http/1.1"}
	tr.TLSClientConfig = cfg
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
}

// NewClient constructs a hardened read-only MITECO IEPNB GeoServer WFS client.
func NewClient(opts ...ClientOption) *Client {
	c := &Client{
		baseURL:          DefaultBaseURL,
		retryDelay:       defaultRetryDelay,
		nowFunc:          time.Now,
		maxResponseBytes: defaultMaxResponseBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if c.httpClient == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		pinHTTP1(tr)
		if c.loopbackOverride {
			// Never route validated loopback overrides through HTTP(S)_PROXY
			// and enforce a loopback-only dialer.
			tr.Proxy = nil
			tr.DialContext = makeLoopbackDialContext()
		}
		c.httpClient = &http.Client{
			Transport:     tr,
			CheckRedirect: makeRedirectChecker(c.baseURL, c.loopbackOverride),
		}
	} else {
		cloned := *c.httpClient
		cloned.CheckRedirect = makeRedirectChecker(c.baseURL, c.loopbackOverride)
		c.httpClient = &cloned
	}
	return c
}

func canonicalPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if equalFoldASCII(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// makeRedirectChecker enforces strict 3-tuple RFC 6454 origin parity (scheme, host, port) AND
// preserves the authorized WFS GET operation, canonical path, and exact original KVP query set.
func makeRedirectChecker(baseRaw string, loopbackOnly bool) func(req *http.Request, via []*http.Request) error {
	baseU, _ := url.Parse(baseRaw)
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream exceeded redirect limit"}}
		}
		if len(via) == 0 || via[0] == nil || via[0].URL == nil || req == nil || req.URL == nil {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect target could not be verified"}}
		}
		origReq := via[0]
		orig := baseU
		if orig == nil {
			orig = origReq.URL
		}
		if req.Method != http.MethodGet {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect changed HTTP method (blocked)"}}
		}
		if !equalFoldASCII(orig.Scheme, req.URL.Scheme) {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream attempted cross-scheme redirect (blocked)"}}
		}
		if !equalFoldASCII(orig.Hostname(), req.URL.Hostname()) || canonicalPort(orig) != canonicalPort(req.URL) {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream attempted cross-origin redirect (blocked)"}}
		}
		if req.URL.User != nil {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect contained credentials (blocked)"}}
		}
		if req.URL.Fragment != "" {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect contained a fragment (blocked)"}}
		}
		if !isSameCanonicalPath(origReq.URL, req.URL) {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect altered the WFS endpoint path (blocked)"}}
		}
		if !sameWFSQuerySet(origReq.URL.RawQuery, req.URL.RawQuery) {
			return &nonRetryableError{err: &UpstreamError{Message: "upstream redirect altered or dropped WFS query parameters (blocked)"}}
		}
		if loopbackOnly {
			req.URL.Scheme = strings.ToLower(req.URL.Scheme)
			host := strings.ToLower(req.URL.Hostname())
			if !isLoopbackHost(host) {
				return &nonRetryableError{err: &UpstreamError{Message: "loopback override blocked non-loopback redirect"}}
			}
			port := req.URL.Port()
			if strings.Contains(host, ":") {
				if port != "" {
					req.URL.Host = "[" + host + "]:" + port
				} else {
					req.URL.Host = "[" + host + "]"
				}
			} else if port != "" {
				req.URL.Host = host + ":" + port
			} else {
				req.URL.Host = host
			}
		}
		return nil
	}
}

func isSameCanonicalPath(origURL, targetURL *url.URL) bool {
	if origURL == nil || targetURL == nil {
		return false
	}
	rawLower := strings.ToLower(targetURL.RawPath)
	if strings.Contains(rawLower, "%2f") || strings.Contains(rawLower, "%5c") || strings.Contains(rawLower, "%2e") {
		return false
	}
	origEsc := origURL.EscapedPath()
	targetEsc := targetURL.EscapedPath()
	targetEscLower := strings.ToLower(targetEsc)
	if strings.Contains(targetEsc, "..") || strings.Contains(targetEsc, "//") ||
		strings.Contains(targetEscLower, "%2f") || strings.Contains(targetEscLower, "%5c") || strings.Contains(targetEscLower, "%2e") {
		return false
	}
	if strings.HasSuffix(targetEsc, "//") {
		return false
	}
	return strings.TrimSuffix(origEsc, "/") == strings.TrimSuffix(targetEsc, "/")
}

func sameWFSQuerySet(origRaw, targetRaw string) bool {
	if strings.Contains(targetRaw, ";") {
		return false
	}
	origQ, err1 := url.ParseQuery(origRaw)
	targetQ, err2 := url.ParseQuery(targetRaw)
	if err1 != nil || err2 != nil {
		return false
	}
	if len(origQ) != len(targetQ) {
		return false
	}
	for k, origVals := range origQ {
		targetVals, ok := targetQ[k]
		if !ok || len(origVals) != len(targetVals) {
			return false
		}
		a := append([]string(nil), origVals...)
		b := append([]string(nil), targetVals...)
		sort.Strings(a)
		sort.Strings(b)
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
	}
	return true
}

// LocalTestOverride reports whether responses come from somewhere other than the official origin.
func (c *Client) LocalTestOverride() bool {
	return c.loopbackOverride || c.baseURL != DefaultBaseURL
}

// Now returns the client clock.
func (c *Client) Now() time.Time { return c.nowFunc() }

// FetchWFS performs one read-only GetFeature request against another IEPNB WFS route with the
// same transport, redirect, retry, and size guards as the protected-area queries. explain is
// also applied to JSON exception reports, which GeoServer can send with HTTP 200.
func (c *Client) FetchWFS(ctx context.Context, path string, q url.Values, routeLabel string, explain ExceptionParser) ([]byte, error) {
	scoped := *c
	scoped.explain = explain
	return scoped.getWFSJSONObject(ctx, strings.TrimRight(c.baseURL, "/")+path+"?"+q.Encode(), routeLabel)
}

func (c *Client) sourceInfo() SourceInfo {
	s := sourceIEPNB
	if c.LocalTestOverride() {
		s.LocalTestOverride = true
		s.Service = "GeoServer WFS 2.0.0 (OGC) — normalized non-geometry extract [local test override]"
	}
	return s
}

func (c *Client) buildWFSURL(layer LayerInfo, q url.Values) string {
	return strings.TrimRight(c.baseURL, "/") + layer.EndpointPath + "?" + q.Encode()
}

// ListLayers returns the static catalog of both verified MITECO IEPNB GeoServer WFS layers.
func (c *Client) ListLayers() *LayersResult {
	layers := SupportedLayers()
	return &LayersResult{
		Count:        len(layers),
		Layers:       layers,
		MetadataNote: layersMetadataNote,
		Source:       c.sourceInfo(),
	}
}

// CheckPoint concurrently screens both RN2000:rn2000_2024 and ENP:enp_2024 around (Lat, Lon) using a WGS84 CRS:84 bbox.
func (c *Client) CheckPoint(ctx context.Context, opts CheckPointOptions) (*CheckPointResult, error) {
	if opts.ToleranceM == 0 {
		opts.ToleranceM = DefaultCheckToleranceM
	}
	if opts.Limit == 0 {
		opts.Limit = DefaultCheckLimit
	}
	if err := ValidateCheckPointOptions(opts); err != nil {
		return nil, err
	}

	bbox := ComputeWGS84BBox(opts.Lat, opts.Lon, float64(opts.ToleranceM))
	bboxParam := FormatBBoxCRS84(bbox)
	layers := SupportedLayers()

	type layerOutcome struct {
		check      LayerCheck
		hasPosHits bool
		warnings   []string
		err        error
	}
	outcomes := make([]layerOutcome, len(layers))

	fanCtx, cancelFan := context.WithCancelCause(ctx)
	defer cancelFan(nil)

	var wg sync.WaitGroup
	wg.Add(len(layers))
	for i, l := range layers {
		go func(idx int, layer LayerInfo) {
			defer wg.Done()
			check, hasPos, warns, err := c.fetchPointLayer(fanCtx, layer, bboxParam, opts.Limit)
			if err != nil {
				var upErr *UpstreamError
				if errors.As(err, &upErr) && upErr.Blocked {
					cancelFan(err)
				}
				outcomes[idx] = layerOutcome{err: err}
				return
			}
			outcomes[idx] = layerOutcome{check: check, hasPosHits: hasPos, warnings: warns}
		}(i, l)
	}
	wg.Wait()

	for _, o := range outcomes {
		if o.err != nil {
			var upErr *UpstreamError
			if errors.As(o.err, &upErr) && upErr.Blocked {
				return nil, o.err
			}
		}
	}
	if cause := context.Cause(fanCtx); cause != nil {
		var upErr *UpstreamError
		if errors.As(cause, &upErr) && upErr.Blocked {
			return nil, cause
		}
	}

	checks := make([]LayerCheck, 0, len(layers))
	matchedLayers := make([]string, 0, len(layers))
	var truncatedLayers []string
	var warnings []string
	anyMatch := false
	anyIncomplete := false

	for _, o := range outcomes {
		if o.err != nil {
			return nil, o.err
		}
		checks = append(checks, o.check)
		warnings = append(warnings, o.warnings...)
		if o.hasPosHits {
			anyMatch = true
			matchedLayers = append(matchedLayers, o.check.Key)
		}
		if o.check.Truncated {
			anyIncomplete = true
			truncatedLayers = append(truncatedLayers, o.check.Key)
			if opts.Limit >= MaxCheckLimit {
				warnings = append(warnings, fmt.Sprintf("layer %s returned truncated results (%d shown at maximum limit %d; reduce --tolerance-m or narrow the query)", o.check.Key, o.check.Shown, MaxCheckLimit))
			} else {
				warnings = append(warnings, fmt.Sprintf("layer %s returned truncated results (%d shown; increase --limit to inspect more)", o.check.Key, o.check.Shown))
			}
		}
		if o.check.NumberMatched == nil {
			anyIncomplete = true
			warnings = append(warnings, fmt.Sprintf("layer %s did not report numberMatched from GeoServer; match completeness cannot be guaranteed", o.check.Key))
		}
		if o.check.InProtectedBBoxMatches == nil {
			anyIncomplete = true
		}
	}

	// Incomplete->null precedence: any truncated or missing-count layer yields null aggregate
	// while retaining positive match evidence in MatchedLayers and Layers.
	var hasProtected *bool
	if anyIncomplete {
		hasProtected = nil
	} else if anyMatch {
		hasProtected = boolPtr(true)
	} else {
		hasProtected = boolPtr(false)
	}

	return &CheckPointResult{
		QueryLat:            opts.Lat,
		QueryLon:            opts.Lon,
		ToleranceM:          opts.ToleranceM,
		QueryBBoxCRS84:      bbox,
		RetrievedAt:         c.nowFunc().UTC().Format(time.RFC3339),
		HasProtectedMatches: hasProtected,
		MatchedLayerCount:   len(matchedLayers),
		MatchedLayers:       matchedLayers,
		TruncatedLayers:     truncatedLayers,
		Layers:              checks,
		Warnings:            dedupeStrings(warnings),
		Disclaimer:          protectedDisclaimerText,
		Source:              c.sourceInfo(),
	}, nil
}

func (c *Client) fetchPointLayer(ctx context.Context, layer LayerInfo, bboxParam string, limit int) (LayerCheck, bool, []string, error) {
	q := url.Values{}
	q.Set("service", "WFS")
	q.Set("version", "2.0.0")
	q.Set("request", "GetFeature")
	q.Set("typeNames", layer.WFSLayer)
	q.Set("outputFormat", "application/json")
	q.Set("propertyName", strings.Join(layer.PropertyNames, ","))
	q.Set("bbox", bboxParam)
	q.Set("count", strconv.Itoa(limit))

	body, err := c.getWFSJSONObject(ctx, c.buildWFSURL(layer, q), layer.Key)
	if err != nil {
		return LayerCheck{}, false, nil, err
	}
	col, err := parseFeatureCollectionStrict(ctx, body, layer.Key, limit)
	if err != nil {
		return LayerCheck{}, false, nil, err
	}
	sites, warnings := normalizeSiteFeatures(layer, col.Features)
	if err := validateLayerSites(layer, sites); err != nil {
		return LayerCheck{}, false, nil, err
	}
	warnings = append(warnings, countMetadataWarnings(layer.Key, col)...)

	truncatedByCap := col.WireCount > len(sites)
	truncated := truncatedByCap || col.HasNextLink || (col.NumberMatched != nil && *col.NumberMatched > len(sites)) || (col.NumberMatched == nil && limit > 0 && col.WireCount >= limit)
	hasPos := col.WireCount > 0 || (col.NumberMatched != nil && *col.NumberMatched > 0)

	var inMatch *bool
	if !truncated && col.NumberMatched != nil {
		if hasPos {
			inMatch = boolPtr(true)
		} else {
			inMatch = boolPtr(false)
		}
	}

	return LayerCheck{
		Key:                    layer.Key,
		Dataset:                layer.Dataset,
		WFSLayer:               layer.WFSLayer,
		Description:            layer.Description,
		InProtectedBBoxMatches: inMatch,
		NumberMatched:          col.NumberMatched,
		NumberReturned:         col.NumberReturned,
		Shown:                  len(sites),
		Truncated:              truncated,
		Matches:                sites,
	}, hasPos, warnings, nil
}

// SearchRN2000 searches Red Natura 2000 sites (RN2000:rn2000_2024) by optional name query, type (A/B/C), and scope.
func (c *Client) SearchRN2000(ctx context.Context, opts SearchRN2000Options) (*SearchResult, error) {
	norm, err := ValidateSearchRN2000Options(opts)
	if err != nil {
		return nil, err
	}
	var clauses []string
	filters := map[string]string{}
	if norm.Query != "" {
		clauses = append(clauses, fmt.Sprintf("nombre ILIKE '%%%s%%'", escapeCQLString(norm.Query)))
		filters["query"] = norm.Query
	}
	if norm.Type != "" {
		clauses = append(clauses, fmt.Sprintf("figura='%s'", escapeCQLString(norm.Type)))
		filters["type"] = norm.Type
	}
	if norm.Scope != "" {
		clauses = append(clauses, fmt.Sprintf("ambito='%s'", escapeCQLString(norm.Scope)))
		filters["scope"] = norm.Scope
	}
	return c.executeSearch(ctx, rn2000Layer, clauses, filters, "id_ref A", norm.Limit)
}

// SearchENP searches Espacios Naturales Protegidos (ENP:enp_2024) by optional name query, designation, and scope.
func (c *Client) SearchENP(ctx context.Context, opts SearchENPOptions) (*SearchResult, error) {
	norm, err := ValidateSearchENPOptions(opts)
	if err != nil {
		return nil, err
	}
	var clauses []string
	filters := map[string]string{}
	if norm.Query != "" {
		clauses = append(clauses, fmt.Sprintf("nombre ILIKE '%%%s%%'", escapeCQLString(norm.Query)))
		filters["query"] = norm.Query
	}
	if norm.Designation != "" {
		clauses = append(clauses, fmt.Sprintf("figura ILIKE '%%%s%%'", escapeCQLString(norm.Designation)))
		filters["designation"] = norm.Designation
	}
	if norm.Scope != "" {
		clauses = append(clauses, fmt.Sprintf("ambito='%s'", escapeCQLString(norm.Scope)))
		filters["scope"] = norm.Scope
	}
	return c.executeSearch(ctx, enpLayer, clauses, filters, "id_ref_es A", norm.Limit)
}

func (c *Client) executeSearch(ctx context.Context, layer LayerInfo, clauses []string, filters map[string]string, sortBy string, limit int) (*SearchResult, error) {
	q := url.Values{}
	q.Set("service", "WFS")
	q.Set("version", "2.0.0")
	q.Set("request", "GetFeature")
	q.Set("typeNames", layer.WFSLayer)
	q.Set("outputFormat", "application/json")
	q.Set("propertyName", strings.Join(layer.PropertyNames, ","))
	q.Set("count", strconv.Itoa(limit))
	q.Set("sortBy", sortBy)
	if len(clauses) > 0 {
		q.Set("cql_filter", strings.Join(clauses, " AND "))
	}

	body, err := c.getWFSJSONObject(ctx, c.buildWFSURL(layer, q), layer.Key)
	if err != nil {
		return nil, err
	}
	col, err := parseFeatureCollectionStrict(ctx, body, layer.Key, limit)
	if err != nil {
		return nil, err
	}
	sites, warnings := normalizeSiteFeatures(layer, col.Features)
	if err := validateLayerSites(layer, sites); err != nil {
		return nil, err
	}
	if err := validateSearchFilterMatches(layer, filters, sites); err != nil {
		return nil, err
	}
	warnings = append(warnings, countMetadataWarnings(layer.Key, col)...)

	truncated := col.WireCount > len(sites) || col.HasNextLink || (col.NumberMatched != nil && *col.NumberMatched > len(sites)) || (col.NumberMatched == nil && limit > 0 && col.WireCount >= limit)
	if truncated {
		if limit >= MaxSearchLimit {
			warnings = append(warnings, fmt.Sprintf("%s returned truncated results (%d shown at maximum limit %d; narrow filters to inspect more)", layer.Key, len(sites), MaxSearchLimit))
		} else {
			warnings = append(warnings, fmt.Sprintf("%s returned truncated results (%d shown; increase --limit to inspect more)", layer.Key, len(sites)))
		}
	}
	if col.NumberMatched == nil {
		warnings = append(warnings, fmt.Sprintf("%s did not report numberMatched from GeoServer; match completeness cannot be guaranteed", layer.Key))
	}

	if len(filters) == 0 {
		filters = nil
	}

	return &SearchResult{
		Dataset:        layer.Dataset,
		WFSLayer:       layer.WFSLayer,
		Filters:        filters,
		RetrievedAt:    c.nowFunc().UTC().Format(time.RFC3339),
		NumberMatched:  col.NumberMatched,
		NumberReturned: col.NumberReturned,
		Shown:          len(sites),
		Truncated:      truncated,
		Sites:          sites,
		Warnings:       dedupeStrings(warnings),
		Source:         c.sourceInfo(),
	}, nil
}

// GetSite performs an exact site code lookup across RN2000 and/or ENP (returning NotFoundError on verified empty miss).
func (c *Client) GetSite(ctx context.Context, opts SiteLookupOptions) (*SiteLookupResult, error) {
	norm, err := ValidateSiteLookupOptions(opts)
	if err != nil {
		return nil, err
	}

	var targets []LayerInfo
	switch norm.Dataset {
	case "rn2000":
		targets = []LayerInfo{cloneLayerInfo(rn2000Layer)}
	case "enp":
		targets = []LayerInfo{cloneLayerInfo(enpLayer)}
	default:
		targets = SupportedLayers()
	}

	type lookupOutcome struct {
		layer         LayerInfo
		sites         []SiteRecord
		numberMatched *int
		hasNextLink   bool
		truncated     bool
		warnings      []string
		err           error
	}
	outcomes := make([]lookupOutcome, len(targets))

	fanCtx, cancelFan := context.WithCancelCause(ctx)
	defer cancelFan(nil)

	escaped := escapeCQLString(norm.Code)
	var wg sync.WaitGroup
	wg.Add(len(targets))
	for i, l := range targets {
		go func(idx int, layer LayerInfo) {
			defer wg.Done()
			q := url.Values{}
			q.Set("service", "WFS")
			q.Set("version", "2.0.0")
			q.Set("request", "GetFeature")
			q.Set("typeNames", layer.WFSLayer)
			q.Set("outputFormat", "application/json")
			q.Set("propertyName", strings.Join(layer.PropertyNames, ","))
			q.Set("count", strconv.Itoa(siteLookupLimit))
			if layer.Dataset == "rn2000" {
				q.Set("cql_filter", fmt.Sprintf("strTrim(id_ref)='%s' OR strTrim(id_ref_es)='%s'", escaped, escaped))
			} else {
				q.Set("cql_filter", fmt.Sprintf("strTrim(id_ref_es)='%s' OR strTrim(id_ref)='%s'", escaped, escaped))
			}

			body, err := c.getWFSJSONObject(fanCtx, c.buildWFSURL(layer, q), layer.Key+"_site")
			if err != nil {
				var upErr *UpstreamError
				if errors.As(err, &upErr) && upErr.Blocked {
					cancelFan(err)
				}
				outcomes[idx] = lookupOutcome{layer: layer, err: err}
				return
			}
			col, err := parseFeatureCollectionStrict(fanCtx, body, layer.Key+"_site", siteLookupLimit)
			if err != nil {
				outcomes[idx] = lookupOutcome{layer: layer, err: err}
				return
			}
			sites, warns := normalizeSiteFeatures(layer, col.Features)
			if err := validateLayerSites(layer, sites); err != nil {
				outcomes[idx] = lookupOutcome{layer: layer, err: err}
				return
			}
			if err := validateSiteCodeMatches(layer, norm.Code, col.Features, sites); err != nil {
				outcomes[idx] = lookupOutcome{layer: layer, err: err}
				return
			}
			warns = append(warns, countMetadataWarnings(layer.Key, col)...)
			trunc := col.WireCount > len(sites) || col.HasNextLink || (col.NumberMatched != nil && *col.NumberMatched > len(sites)) || (col.NumberMatched == nil && col.WireCount >= siteLookupLimit)
			outcomes[idx] = lookupOutcome{
				layer:         layer,
				sites:         sites,
				numberMatched: col.NumberMatched,
				hasNextLink:   col.HasNextLink,
				truncated:     trunc,
				warnings:      warns,
			}
		}(i, l)
	}
	wg.Wait()

	for _, o := range outcomes {
		if o.err != nil {
			var upErr *UpstreamError
			if errors.As(o.err, &upErr) && upErr.Blocked {
				return nil, o.err
			}
		}
	}
	if cause := context.Cause(fanCtx); cause != nil {
		var upErr *UpstreamError
		if errors.As(cause, &upErr) && upErr.Blocked {
			return nil, cause
		}
	}

	var matches []SiteRecord
	var warnings []string
	var truncatedLayers []string
	anyUnknownCount := false
	anyPositiveMatched := false
	anyNextLink := false

	for _, o := range outcomes {
		if o.err != nil {
			return nil, o.err
		}
		matches = append(matches, o.sites...)
		warnings = append(warnings, o.warnings...)
		if o.truncated {
			truncatedLayers = append(truncatedLayers, o.layer.Key)
			warnings = append(warnings, fmt.Sprintf("%s returned truncated site lookup results (%d shown)", o.layer.Key, len(o.sites)))
		}
		if o.hasNextLink {
			anyNextLink = true
		}
		if o.numberMatched == nil {
			anyUnknownCount = true
			warnings = append(warnings, fmt.Sprintf("%s did not report numberMatched from GeoServer", o.layer.Key))
		} else if *o.numberMatched > 0 {
			anyPositiveMatched = true
		}
	}

	if len(matches) == 0 {
		if anyPositiveMatched {
			return nil, &UpstreamError{Message: fmt.Sprintf("unable to certify absence of site %q because GeoServer reported positive numberMatched with an empty feature page", norm.Code)}
		}
		if anyNextLink {
			return nil, &UpstreamError{Message: fmt.Sprintf("unable to certify absence of site %q because GeoServer returned a next pagination link on an empty page", norm.Code)}
		}
		if anyUnknownCount {
			return nil, &UpstreamError{Message: fmt.Sprintf("unable to certify absence of site %q because GeoServer omitted numberMatched", norm.Code)}
		}
		if len(truncatedLayers) > 0 {
			return nil, &UpstreamError{Message: fmt.Sprintf("unable to certify absence of site %q because GeoServer returned a truncated empty response", norm.Code)}
		}
		return nil, &NotFoundError{Message: fmt.Sprintf("site %q not found in %s", norm.Code, norm.Dataset)}
	}

	return &SiteLookupResult{
		Code:            norm.Code,
		Dataset:         norm.Dataset,
		RetrievedAt:     c.nowFunc().UTC().Format(time.RFC3339),
		Count:           len(matches),
		Truncated:       len(truncatedLayers) > 0,
		TruncatedLayers: truncatedLayers,
		Matches:         matches,
		Warnings:        dedupeStrings(warnings),
		Source:          c.sourceInfo(),
	}, nil
}

func validateSiteCodeMatches(layer LayerInfo, code string, rawFeats []rawFeature, sites []SiteRecord) error {
	for i, s := range sites {
		if i < len(rawFeats) && !rawFeats[i].HasProperties {
			return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s site lookup feature[%d] had null properties and cannot verify code %q", layer.Key, i, code)}
		}
		if !strings.EqualFold(s.IDRef, code) && !strings.EqualFold(s.IDRefES, code) {
			return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s site lookup returned mismatched site (id_ref=%q, id_ref_es=%q) for requested code %q", layer.Key, s.IDRef, s.IDRefES, code)}
		}
	}
	return nil
}

func validateSearchFilterMatches(layer LayerInfo, filters map[string]string, sites []SiteRecord) error {
	for i, s := range sites {
		if wantType, ok := filters["type"]; ok && wantType != "" {
			if !strings.EqualFold(s.DesignationCode, wantType) {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s search feature[%d] returned figura=%q, violating requested type=%q", layer.Key, i, s.DesignationCode, wantType)}
			}
		}
		if wantScope, ok := filters["scope"]; ok && wantScope != "" {
			if !strings.EqualFold(s.Scope, wantScope) {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s search feature[%d] returned ambito=%q, violating requested scope=%q", layer.Key, i, s.Scope, wantScope)}
			}
		}
		if wantQuery, ok := filters["query"]; ok && wantQuery != "" {
			if !containsFolded(s.Name, wantQuery) {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s search feature[%d] returned nombre=%q, violating requested query=%q", layer.Key, i, s.Name, wantQuery)}
			}
		}
		if wantDesig, ok := filters["designation"]; ok && wantDesig != "" {
			if !containsFolded(s.Designation, wantDesig) {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s search feature[%d] returned figura=%q, violating requested designation=%q", layer.Key, i, s.Designation, wantDesig)}
			}
		}
	}
	return nil
}

func countMetadataWarnings(label string, col *parsedCollection) []string {
	var warnings []string
	if col.NumberReturned == nil {
		warnings = append(warnings, fmt.Sprintf("%s did not report numberReturned from GeoServer", label))
	}
	if col.NumberMatched == nil && col.HasTotalFeaturesKey {
		warnings = append(warnings, fmt.Sprintf("%s reported totalFeatures without WFS numberMatched; totalFeatures is not used to certify zero matches", label))
	}
	if col.NumberMatched != nil && col.TotalFeatures != nil && *col.NumberMatched != *col.TotalFeatures {
		warnings = append(warnings, fmt.Sprintf("%s totalFeatures (%d) disagreed with numberMatched (%d)", label, *col.TotalFeatures, *col.NumberMatched))
	}
	return warnings
}

func (c *Client) getWFSJSONObject(ctx context.Context, endpoint, routeLabel string) ([]byte, error) {
	return c.getWithRetry(ctx, endpoint, routeLabel, "application/json")
}

func (c *Client) getWithRetry(ctx context.Context, endpoint, routeLabel, accept string) ([]byte, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultHTTPTimeout)
		defer cancel()
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		body, retryWait, err := c.doSingleGET(ctx, endpoint, routeLabel, accept)
		if err == nil {
			return body, nil
		}
		lastErr = err

		var nr *nonRetryableError
		if errors.As(err, &nr) {
			return nil, nr.err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt == 0 {
			wait := retryWait
			if wait < 0 {
				return nil, err
			}
			if wait == 0 {
				wait = c.retryDelay
			}
			if wait > 0 {
				if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= wait {
					return nil, err
				}
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			}
		}
	}
	return nil, lastErr
}

func (c *Client) doSingleGET(ctx context.Context, endpoint, routeLabel, accept string) ([]byte, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("failed to build request for %s", routeLabel)}}
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		var nr *nonRetryableError
		if errors.As(err, &nr) {
			return nil, -1, nr
		}
		if isMalformedRedirectError(err) {
			return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("upstream returned malformed redirect target on %s", routeLabel)}}
		}
		if isPermanentTLSError(err) {
			return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("TLS verification failed fetching %s", routeLabel)}}
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, 0, context.DeadlineExceeded
		}
		return nil, 0, &UpstreamError{Message: fmt.Sprintf("network error fetching %s", routeLabel)}
	}
	defer resp.Body.Close()

	// Classify 403/429 immediately at headers without reading body or retrying.
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		ra := sanitizeRetryAfterHeader(resp.Header.Get("Retry-After"))
		return nil, -1, &nonRetryableError{err: &UpstreamError{
			StatusCode: resp.StatusCode,
			Blocked:    true,
			RetryAfter: ra,
			Message:    fmt.Sprintf("IEPNB WFS blocked or rate-limited %s (HTTP %d)", routeLabel, resp.StatusCode),
		}}
	}

	// Single bounded retry ONLY on HTTP 503; blank, conflicting, unparseable, or >5s Retry-After fails closed.
	if resp.StatusCode == http.StatusServiceUnavailable {
		raValues := resp.Header.Values("Retry-After")
		wait, ra, ok := parseBoundedRetryAfterHeaders(raValues, c.nowFunc())
		if !ok {
			return nil, -1, &nonRetryableError{err: &UpstreamError{
				StatusCode: resp.StatusCode,
				RetryAfter: ra,
				Message:    fmt.Sprintf("IEPNB WFS service unavailable on %s (HTTP 503)", routeLabel),
			}}
		}
		return nil, wait, &UpstreamError{
			StatusCode: resp.StatusCode,
			RetryAfter: ra,
			Message:    fmt.Sprintf("IEPNB WFS service unavailable on %s (HTTP 503)", routeLabel),
		}
	}

	if resp.StatusCode != http.StatusOK {
		if msg := c.readException(resp); msg != "" {
			return nil, -1, &nonRetryableError{err: &UpstreamError{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("IEPNB WFS exception on %s (HTTP %d): %s", routeLabel, resp.StatusCode, msg),
			}}
		}
		return nil, -1, &nonRetryableError{err: &UpstreamError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("IEPNB WFS returned unexpected HTTP %d on %s", resp.StatusCode, routeLabel),
		}}
	}

	limit := c.maxResponseBytes
	if limit <= 0 {
		limit = defaultMaxResponseBytes
	}
	limited := io.LimitReader(resp.Body, limit+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		if isCorruptCompressionError(err) {
			return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("corrupt compressed response reading %s", routeLabel)}}
		}
		return nil, 0, &UpstreamError{Message: fmt.Sprintf("interrupted response reading %s", routeLabel)}
	}
	if int64(len(body)) > limit {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("IEPNB WFS response for %s exceeded %d-byte safety limit", routeLabel, limit)}}
	}
	if !utf8.Valid(body) {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("IEPNB WFS response for %s contained invalid UTF-8", routeLabel)}}
	}

	trimmed := trimJSONWhitespace(body)
	if len(trimmed) == 0 {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("IEPNB WFS response for %s was empty", routeLabel)}}
	}

	if c.explain != nil {
		if msg, ok := c.explain(trimmed); ok {
			return nil, -1, &nonRetryableError{err: &UpstreamError{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("IEPNB WFS exception on %s: %s", routeLabel, msg),
			}}
		}
	}

	// GeoServer may return HTTP 200 with an XML ExceptionReport on certain WFS faults.
	if trimmed[0] == '<' {
		xmlSlice := trimmed
		if len(xmlSlice) > maxExceptionBodyBytes {
			xmlSlice = xmlSlice[:maxExceptionBodyBytes]
		}
		if msg := parseOWSExceptionXML(xmlSlice); msg != "" && c.explain == nil {
			return nil, -1, &nonRetryableError{err: &UpstreamError{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("IEPNB WFS exception on %s: %s", routeLabel, msg),
			}}
		}
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("IEPNB WFS response for %s returned XML instead of GeoJSON", routeLabel)}}
	}
	if trimmed[0] != '{' {
		return nil, -1, &nonRetryableError{err: &UpstreamError{Message: fmt.Sprintf("IEPNB WFS response for %s was not a valid JSON object", routeLabel)}}
	}
	return trimmed, 0, nil
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func sanitizeRetryAfterHeader(raw string) string {
	val := strings.TrimSpace(raw)
	if val == "" || len(val) > 64 {
		return ""
	}
	if len(val) <= 10 && isAllASCIIUnsignedDigits(val) {
		if _, err := strconv.ParseUint(val, 10, 64); err == nil {
			return val
		}
	}
	if t, err := http.ParseTime(val); err == nil {
		return t.UTC().Format(http.TimeFormat)
	}
	return ""
}

func (c *Client) readException(resp *http.Response) string {
	if c.explain == nil {
		return readBoundedOWSException(resp.Body, resp.Header.Get("Content-Type"))
	}
	// A partial error body is still useful, so a read error is ignored here.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxExceptionBodyBytes))
	msg, _ := c.explain(body)
	return msg
}

func readBoundedOWSException(r io.Reader, contentType string) string {
	ct := strings.ToLower(contentType)
	if ct != "" && !strings.Contains(ct, "xml") && !strings.Contains(ct, "text/plain") {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(r, maxExceptionBodyBytes))
	if err != nil || len(b) == 0 || !utf8.Valid(b) {
		return ""
	}
	return parseOWSExceptionXML(b)
}

func parseOWSExceptionXML(raw []byte) string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var texts []string
	totalRunes := 0
	truncated := false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == "ExceptionText" || se.Name.Local == "ServiceException" {
			var text string
			if err := dec.DecodeElement(&text, &se); err == nil {
				// Normalize BiDi/control characters BEFORE redaction so control characters cannot
				// split URLs/parameters during redaction and reassemble them afterward.
				normalized := normalizeDiagnosticControls(text)
				redacted := redactUpstreamDiagnosticText(normalized)
				cleaned := cleanSingleLine(redacted, maxExceptionMessageRunes)
				if cleaned == "" {
					continue
				}
				if len(texts) >= maxExceptionMessages {
					truncated = true
					break
				}
				rem := maxExceptionTotalRunes - totalRunes
				if rem <= 0 {
					truncated = true
					break
				}
				runes := []rune(cleaned)
				if len(runes) > rem {
					cleaned = string(runes[:rem])
					truncated = true
				}
				texts = append(texts, cleaned)
				totalRunes += len([]rune(cleaned))
			}
		}
	}
	out := strings.Join(texts, "; ")
	if truncated && out != "" {
		out += " ..."
	}
	return out
}

func normalizeDiagnosticControls(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isBiDiOrLineSep(r) || isInvisibleOrFillerRune(r) {
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func redactUpstreamDiagnosticText(s string) string {
	out := redactURLRe.ReplaceAllString(s, "[redacted-url]")
	out = redactSchemeRelURLRe.ReplaceAllString(out, "$1[redacted-url]")
	out = redactCredRe.ReplaceAllString(out, "[redacted-credentials]")
	out = redactFilterRe.ReplaceAllString(out, "$1=[redacted]")
	out = redactBBoxRe.ReplaceAllString(out, "bbox=[redacted]")
	out = redactSecretRe.ReplaceAllString(out, "$1=[redacted]")
	out = redactQueryRe.ReplaceAllString(out, "?[redacted-query]")
	return out
}

func isPermanentTLSError(err error) bool {
	var (
		unknownAuth   x509.UnknownAuthorityError
		certInvalid   x509.CertificateInvalidError
		hostErr       x509.HostnameError
		sysRootsErr   x509.SystemRootsError
		constraintErr x509.ConstraintViolationError
		critExtErr    x509.UnhandledCriticalExtension
		recordHdrErr  tls.RecordHeaderError
		certVerifyErr *tls.CertificateVerificationError
	)
	if errors.As(err, &unknownAuth) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &sysRootsErr) ||
		errors.As(err, &constraintErr) ||
		errors.As(err, &critExtErr) ||
		errors.As(err, &recordHdrErr) ||
		errors.As(err, &certVerifyErr) {
		return true
	}
	return false
}

func isCorruptCompressionError(err error) bool {
	if errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) {
		return true
	}
	var flateErr flate.CorruptInputError
	return errors.As(err, &flateErr)
}

func cleanSingleLine(s string, maxRunes int) string {
	var b strings.Builder
	count := 0
	prevSpace := false
	for _, r := range strings.TrimSpace(s) {
		if isBiDiOrLineSep(r) {
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			r = ' '
		}
		if r == ' ' {
			if prevSpace || count == 0 {
				continue
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func trimJSONWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t' || b[start] == '\r' || b[start] == '\n') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\r' || b[end-1] == '\n') {
		end--
	}
	return b[start:end]
}

func isMalformedRedirectError(err error) bool {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		msg := strings.ToLower(urlErr.Err.Error())
		if strings.Contains(msg, "location") || strings.Contains(msg, "invalid url escape") || strings.Contains(msg, "missing protocol scheme") || strings.Contains(msg, "invalid port") {
			return true
		}
	}
	return false
}

// parseBoundedRetryAfterHeaders enforces either no Retry-After header or a single unambiguous
// Retry-After header (<= maxRetryAfterSecs). Explicitly blank, multiple/conflicting, unparseable,
// or >5s Retry-After headers fail closed (refuse retry).
func parseBoundedRetryAfterHeaders(values []string, now time.Time) (time.Duration, string, bool) {
	if len(values) == 0 {
		return 0, "", true
	}
	if len(values) > 1 {
		return -1, "", false
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" {
		return -1, "", false
	}
	sanitized := sanitizeRetryAfterHeader(raw)
	wait, ok := parseBoundedRetryAfter(raw, now)
	return wait, sanitized, ok
}

func parseBoundedRetryAfter(val string, now time.Time) (time.Duration, bool) {
	if isAllASCIIUnsignedDigits(val) {
		secs, err := strconv.ParseUint(val, 10, 64)
		if err != nil || secs > maxRetryAfterSecs {
			return -1, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(val); err == nil {
		d := t.Sub(now)
		if d < 0 {
			return 0, true
		}
		if d > maxRetryAfterDelay {
			return -1, false
		}
		return d, true
	}
	return -1, false
}
