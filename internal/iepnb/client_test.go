package iepnb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateLoopbackBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "localhost http", input: "http://localhost:8080", want: "http://localhost:8080"},
		{name: "uppercase LOCALHOST canonicalized", input: "HTTP://LOCALHOST:9090/", want: "http://localhost:9090"},
		{name: "ipv4 loopback", input: "http://127.0.0.1:12345", want: "http://127.0.0.1:12345"},
		{name: "ipv6 loopback", input: "http://[::1]:8443/prefix/", want: "http://[::1]:8443/prefix"},
		{name: "empty fails closed", input: "", wantErr: true},
		{name: "whitespace fails closed", input: "   \t ", wantErr: true},
		{name: "non-loopback host rejected", input: "https://iepnb.gob.es", wantErr: true},
		{name: "non-loopback ip rejected", input: "http://10.0.0.1:8080", wantErr: true},
		{name: "unicode lookalike localhost rejected", input: "http://loca\u017flhost:8080", wantErr: true},
		{name: "credentials rejected", input: "http://user:pass@127.0.0.1:8080", wantErr: true},
		{name: "query rejected", input: "http://127.0.0.1:8080?a=1", wantErr: true},
		{name: "force query rejected", input: "http://127.0.0.1:8080?", wantErr: true},
		{name: "fragment rejected", input: "http://127.0.0.1:8080#frag", wantErr: true},
		{name: "empty fragment rejected", input: "http://127.0.0.1:8080#", wantErr: true},
		{name: "empty port rejected", input: "http://127.0.0.1:", wantErr: true},
		{name: "out of range port rejected", input: "http://127.0.0.1:70000", wantErr: true},
		{name: "unbracketed ipv6 rejected", input: "http://::1", wantErr: true},
		{name: "ipv6 zone id rejected", input: "http://[::1%25lo]:8080", wantErr: true},
		{name: "file scheme rejected", input: "file:///etc/passwd", wantErr: true},
		{name: "invalid utf8 rejected", input: "http://localhost/\xff", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateLoopbackBaseURL(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %q", tt.input, got)
				}
				var ve *ValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("expected *ValidationError, got %T: %v", err, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tt.input, err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLoopbackOverrideBypassesHTTPProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()

	// Mixed-case LOCALHOST with hostile HTTP_PROXY must still connect directly to loopback server.
	mixed := strings.Replace(srv.URL, "127.0.0.1", "LOCALHOST", 1)
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:1")
	t.Setenv("HTTPS_PROXY", "http://192.0.2.1:1")

	validated, err := ValidateLoopbackBaseURL(mixed)
	if err != nil {
		t.Fatalf("ValidateLoopbackBaseURL: %v", err)
	}
	c := NewClient(WithBaseURL(validated), WithRetryDelay(0))
	res, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Query: "Donana", Limit: 5})
	if err != nil {
		t.Fatalf("SearchRN2000 failed (proxy leaked?): %v", err)
	}
	if !res.Source.LocalTestOverride {
		t.Fatal("expected local_test_override=true on loopback override")
	}
}

func TestParseExactSpainCoords(t *testing.T) {
	tests := []struct {
		name     string
		lat, lon string
		wantErr  bool
		wantHint string
	}{
		{name: "Madrid", lat: "40.4168", lon: "-3.7038"},
		{name: "Teide Canary Islands", lat: "28.2724", lon: "-16.6425"},
		{name: "Exact min corner", lat: "26", lon: "-20"},
		{name: "Exact max corner", lat: "45", lon: "6"},
		{name: "Just below min lat rejected exactly", lat: "25.99999999999999999999", lon: "-3.7", wantErr: true},
		{name: "Just above max lat rejected exactly", lat: "45.00000000000000000001", lon: "-3.7", wantErr: true},
		{name: "Swapped coords detected with hint", lat: "-3.7038", lon: "40.4168", wantErr: true, wantHint: "did you mean --lat 40.4168 --lon -3.7038"},
		{name: "Outside Spain no swap hint", lat: "51.5074", lon: "-0.1278", wantErr: true},
		{name: "Outside WGS84", lat: "91", lon: "0", wantErr: true},
		{name: "Leading zero rejected", lat: "040.4", lon: "-3.7", wantErr: true},
		{name: "Huge exponent rejected", lat: "4e9999", lon: "-3.7", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := ParseExactSpainCoords(tt.lat, tt.lon)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for (%s, %s)", tt.lat, tt.lon)
				}
				if tt.wantHint != "" && !strings.Contains(err.Error(), tt.wantHint) {
					t.Fatalf("expected hint %q in error %q", tt.wantHint, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestCQLValidationAndEscaping(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"Doñana", "Doñana"},
		{"Aigüestortes i Estany", "Aigüestortes i Estany"},
		{"Fondo d'Elx", "Fondo d'Elx"},
		{"Urumea ibaia / Río Urumea", "Urumea ibaia / Río Urumea"},
		{"  Parque   Nacional  ", "Parque Nacional"},
	}
	for _, tc := range valid {
		got, err := ValidateCQLSearchText(tc.in, "query")
		if err != nil {
			t.Fatalf("ValidateCQLSearchText(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
	if escaped := escapeCQLString("Fondo d'Elx"); escaped != "Fondo d''Elx" {
		t.Fatalf("escapeCQLString got %q", escaped)
	}

	invalid := []string{
		"", "   ", "%%%", "foo%bar", "foo_bar", "foo*", "foo; DROP TABLE", "foo -- comment",
		"foo /* x */", "a=b", "()", "(a)=b", "---", "///", "bad\x00null", "bad\u202ebidi", "bad\xffutf8",
		strings.Repeat("a", 101),
	}
	for _, bad := range invalid {
		if got, err := ValidateCQLSearchText(bad, "query"); err == nil {
			t.Fatalf("expected rejection for %q, got %q", bad, got)
		}
	}
}

func TestCheckPointTriStateAndConcurrency(t *testing.T) {
	tests := []struct {
		name           string
		rn2000Body     string
		enpBody        string
		limit          int
		wantHas        *bool
		wantMatchedCnt int
		wantTruncated  int
	}{
		{
			name:           "both complete with matches",
			rn2000Body:     `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn.1","geometry":null,"properties":{"id":1,"id_ref":"ES0000024","nombre":"Doñana","figura":"C","desc_figura":"LIC/ZEC + ZEPA","ambito":"Terrestre","superficie_ha":128267.84,"dado_de_baja":0,"es_rn2000":true}}]}`,
			enpBody:        `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp.1","geometry":null,"properties":{"id":2,"id_ref":"555","id_ref_es":"ES0000024","nombre":"Doñana","figura":"Parque Nacional","ambito":"Terrestre","es_enp":true}}]}`,
			limit:          10,
			wantHas:        boolPtr(true),
			wantMatchedCnt: 2,
		},
		{
			name:           "both complete zero matches",
			rn2000Body:     `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`,
			enpBody:        `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`,
			limit:          10,
			wantHas:        boolPtr(false),
			wantMatchedCnt: 0,
		},
		{
			name:           "truncated layer yields null aggregate while preserving positive match",
			rn2000Body:     `{"type":"FeatureCollection","numberMatched":3,"numberReturned":1,"features":[{"type":"Feature","id":"rn.1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana"}}]}`,
			enpBody:        `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`,
			limit:          1,
			wantHas:        nil,
			wantMatchedCnt: 1,
			wantTruncated:  1,
		},
		{
			name:           "missing numberMatched with totalFeatures 0 yields null aggregate (no totalFeatures fallback)",
			rn2000Body:     `{"type":"FeatureCollection","totalFeatures":0,"numberReturned":0,"features":[]}`,
			enpBody:        `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`,
			limit:          10,
			wantHas:        nil,
			wantMatchedCnt: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("User-Agent") != userAgent {
					t.Errorf("unexpected User-Agent: %q", r.Header.Get("User-Agent"))
				}
				q := r.URL.Query()
				if !strings.HasSuffix(q.Get("bbox"), ",CRS:84") {
					t.Errorf("expected CRS:84 bbox, got %q", q.Get("bbox"))
				}
				if strings.Contains(q.Get("propertyName"), "list_ids_ccaa") || strings.Contains(q.Get("propertyName"), "list_normas") {
					t.Errorf("propertyName must exclude Java array fields: %q", q.Get("propertyName"))
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/geoserver/RN2000/wfs":
					_, _ = w.Write([]byte(tt.rn2000Body))
				case "/geoserver/ENP/wfs":
					_, _ = w.Write([]byte(tt.enpBody))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0), WithNowFunc(func() time.Time {
				return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			}))
			res, err := c.CheckPoint(context.Background(), CheckPointOptions{Lat: 37.0, Lon: -6.45, ToleranceM: 10, Limit: tt.limit})
			if err != nil {
				t.Fatalf("CheckPoint error: %v", err)
			}
			if (res.HasProtectedMatches == nil) != (tt.wantHas == nil) {
				t.Fatalf("HasProtectedMatches=%v, want %v", res.HasProtectedMatches, tt.wantHas)
			}
			if res.HasProtectedMatches != nil && *res.HasProtectedMatches != *tt.wantHas {
				t.Fatalf("HasProtectedMatches=%v, want %v", *res.HasProtectedMatches, *tt.wantHas)
			}
			if res.MatchedLayerCount != tt.wantMatchedCnt {
				t.Fatalf("MatchedLayerCount=%d, want %d", res.MatchedLayerCount, tt.wantMatchedCnt)
			}
			if len(res.TruncatedLayers) != tt.wantTruncated {
				t.Fatalf("TruncatedLayers=%v, want len %d", res.TruncatedLayers, tt.wantTruncated)
			}
			if !strings.Contains(res.Disclaimer, "NOT a legal") {
				t.Fatalf("missing disclaimer: %q", res.Disclaimer)
			}
		})
	}
}

func TestGetSiteExactAndNotFoundHonesty(t *testing.T) {
	t.Run("verified empty miss returns NotFoundError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.GetSite(context.Background(), SiteLookupOptions{Code: "es9999999"})
		var nf *NotFoundError
		if !errors.As(err, &nf) {
			t.Fatalf("expected *NotFoundError, got %T: %v", err, err)
		}
	})

	t.Run("empty response without numberMatched returns UpstreamError not NotFoundError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","totalFeatures":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.GetSite(context.Background(), SiteLookupOptions{Code: "ES9999999"})
		var up *UpstreamError
		if !errors.As(err, &up) {
			t.Fatalf("expected *UpstreamError when numberMatched omitted, got %T: %v", err, err)
		}
	})

	t.Run("scrubs java arrays and preserves nil optional values with warning", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/geoserver/ENP/wfs" {
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp.962","geometry":null,"properties":{"id":962,"id_ref":"389013","id_ref_es":"ES702001","nombre":"El Teide","nombre_organismo":"OAPN\n","direcc_fuente_info":"[Ljava.lang.String;@1a2a6fd0","superficie_ha":"not-a-number","dado_de_baja":2,"es_enp":true}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := c.GetSite(context.Background(), SiteLookupOptions{Code: "ES702001"})
		if err != nil {
			t.Fatalf("GetSite error: %v", err)
		}
		if res.Count != 1 {
			t.Fatalf("got count %d, want 1", res.Count)
		}
		m := res.Matches[0]
		if m.ManagingAuthority != "OAPN" {
			t.Fatalf("ManagingAuthority=%q, want OAPN", m.ManagingAuthority)
		}
		if m.SourceReference != "" {
			t.Fatalf("expected Java array artifact scrubbed, got %q", m.SourceReference)
		}
		if m.AreaHA != nil || m.Decommissioned != nil {
			t.Fatalf("expected unparseable optional fields to remain nil, got area=%v decomm=%v", m.AreaHA, m.Decommissioned)
		}
		if m.IsENP == nil || !*m.IsENP {
			t.Fatalf("expected IsENP=true, got %v", m.IsENP)
		}
		if len(res.Warnings) == 0 {
			t.Fatal("expected warning for unparseable optional attributes")
		}
	})
}

func TestStrictGeoJSONParsingRejectsMalformedPayloads(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "duplicate top-level key", body: `{"type":"FeatureCollection","numberMatched":0,"numberMatched":1,"numberReturned":0,"features":[]}`},
		{name: "escaped duplicate key", body: `{"type":"FeatureCollection","\u006eumberMatched":0,"numberMatched":1,"numberReturned":0,"features":[]}`},
		{name: "duplicate property key", body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","geometry":null,"properties":{"nombre":"a","nombre":"b"}}]}`},
		{name: "wrong type", body: `{"type":"Feature","features":[]}`},
		{name: "missing features", body: `{"type":"FeatureCollection","numberMatched":0}`},
		{name: "contradictory numberReturned", body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":2,"features":[{"type":"Feature","geometry":null,"properties":{}}]}`},
		{name: "contradictory numberMatched less than wire", body: `{"type":"FeatureCollection","numberMatched":0,"numberReturned":1,"features":[{"type":"Feature","geometry":null,"properties":{}}]}`},
		{name: "invalid geometry type", body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","geometry":{"type":"Bogus"},"properties":{}}]}`},
		{name: "trailing JSON", body: `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}{}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseFeatureCollectionStrict(context.Background(), []byte(tc.body), "test", 10); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestHTTPRetryAndStatusClassification(t *testing.T) {
	t.Run("503 without Retry-After retries once and succeeds", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1}); err != nil {
			t.Fatalf("expected retry success, got %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("got %d attempts, want 2", calls.Load())
		}
	})

	failClosedCases := []struct {
		name       string
		status     int
		retryAfter []string
		wantBlock  bool
	}{
		{name: "403 zero retries blocked", status: http.StatusForbidden, wantBlock: true},
		{name: "429 zero retries blocked", status: http.StatusTooManyRequests, retryAfter: []string{"10"}, wantBlock: true},
		{name: "500 zero retries", status: http.StatusInternalServerError},
		{name: "502 zero retries", status: http.StatusBadGateway},
		{name: "504 zero retries", status: http.StatusGatewayTimeout},
		{name: "503 explicit blank Retry-After fails closed", status: http.StatusServiceUnavailable, retryAfter: []string{""}},
		{name: "503 whitespace Retry-After fails closed", status: http.StatusServiceUnavailable, retryAfter: []string{"   "}},
		{name: "503 conflicting Retry-After fails closed", status: http.StatusServiceUnavailable, retryAfter: []string{"1", "2"}},
		{name: "503 excessive Retry-After fails closed", status: http.StatusServiceUnavailable, retryAfter: []string{"60"}},
		{name: "503 garbage Retry-After fails closed", status: http.StatusServiceUnavailable, retryAfter: []string{"soon"}},
	}

	for _, tc := range failClosedCases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				for _, v := range tc.retryAfter {
					w.Header().Add("Retry-After", v)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			_, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1})
			if err == nil {
				t.Fatal("expected error")
			}
			if calls.Load() != 1 {
				t.Fatalf("got %d attempts, want 1 (zero retries)", calls.Load())
			}
			var up *UpstreamError
			if !errors.As(err, &up) {
				t.Fatalf("expected *UpstreamError, got %T", err)
			}
			if up.Blocked != tc.wantBlock {
				t.Fatalf("Blocked=%v, want %v", up.Blocked, tc.wantBlock)
			}
		})
	}
}

func TestRedirectGuardAndOWSExceptionRedaction(t *testing.T) {
	t.Run("blocks cross-origin and altered query redirects without leaking URL", func(t *testing.T) {
		for _, target := range []string{
			"https://evil.example/geoserver/RN2000/wfs",
			"/geoserver/ENP/wfs?service=WFS",
			"/geoserver/RN2000/wfs?service=WFS&tampered=1",
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target, http.StatusFound)
			}))
			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			_, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1})
			srv.Close()
			if err == nil {
				t.Fatalf("expected redirect %q to be blocked", target)
			}
			if strings.Contains(err.Error(), "evil.example") || strings.Contains(err.Error(), "tampered=1") {
				t.Fatalf("error leaked redirect target: %q", err.Error())
			}
		}
	})

	t.Run("allows same-origin trailing-slash canonicalization with identical WFS KVP query", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/geoserver/RN2000/wfs" {
				http.Redirect(w, r, "/geoserver/RN2000/wfs/?"+r.URL.RawQuery, http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1}); err != nil {
			t.Fatalf("expected same-origin trailing-slash redirect to succeed, got %v", err)
		}
	})

	t.Run("OWS ExceptionReport redacts URLs and enforces response body cap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><ows:ExceptionReport xmlns:ows="http://www.opengis.net/ows/1.1"><ows:Exception><ows:ExceptionText>Failed at https://internal.secret/db?token=abc123 user:pass@host</ows:ExceptionText></ows:Exception></ows:ExceptionReport>`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1})
		if err == nil {
			t.Fatal("expected OWS exception error")
		}
		if strings.Contains(err.Error(), "internal.secret") || strings.Contains(err.Error(), "abc123") || strings.Contains(err.Error(), "user:pass") {
			t.Fatalf("OWS exception did not redact sensitive text: %q", err.Error())
		}

		// Oversized response cap
		bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"type":"FeatureCollection","features":[],"pad":%q}`, strings.Repeat("x", 2048))
		}))
		defer bigSrv.Close()
		c2 := NewClient(WithBaseURL(bigSrv.URL), WithRetryDelay(0), withMaxResponseBytes(512))
		_, err = c2.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1})
		if err == nil || !strings.Contains(err.Error(), "512-byte safety limit") {
			t.Fatalf("expected safety limit error, got %v", err)
		}
	})
}

func TestTransportOffersOnlyHTTP1(t *testing.T) {
	for _, c := range []*Client{NewClient(), NewClient(WithBaseURL("https://localhost:8443"))} {
		tr := c.httpClient.Transport.(*http.Transport)
		if tr.TLSClientConfig == nil || !slices.Equal(tr.TLSClientConfig.NextProtos, []string{"http/1.1"}) || tr.TLSClientConfig.InsecureSkipVerify {
			t.Errorf("TLS config = %+v", tr.TLSClientConfig)
		}
		if tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
			t.Error("the transport can still negotiate HTTP/2")
		}
	}
}
