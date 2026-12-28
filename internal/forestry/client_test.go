package forestry

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func emptyPage() string { return collectionJSON("0") }

func anyForest(c *Client) error {
	_, err := c.Forests(context.Background(), ForestQuery{})
	return err
}

func TestStatusesAreNeverRetriedExcept503(t *testing.T) {
	for _, code := range []int{400, 403, 404, 429, 500, 502, 504} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			f := newFakeWFS(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(code)
			})
			var ue *UpstreamError
			if err := anyForest(f.client()); !errors.As(err, &ue) || ue.StatusCode != code {
				t.Fatalf("error = %#v", err)
			}
			if ue.Blocked != (code == 403 || code == 429) {
				t.Errorf("Blocked = %v", ue.Blocked)
			}
			if f.hits() != 1 {
				t.Errorf("hits = %d, want 1", f.hits())
			}
		})
	}
}

func TestRetryAfterOn503(t *testing.T) {
	tests := []struct {
		name     string
		header   []string
		wantHits int
	}{
		{"absent", nil, 2},
		{"zero", []string{"0"}, 2},
		{"past date", []string{"Fri, 25 Dec 2026 09:59:59 GMT"}, 2},
		{"duplicates", []string{"0", "0"}, 1},
		{"blank", []string{""}, 1},
		{"conflicting", []string{"0", "1"}, 1},
		{"over limit", []string{"6"}, 1},
		{"date over limit", []string{"Fri, 25 Dec 2026 10:00:06 GMT"}, 1},
		{"wraps time.Duration", []string{"18446744074"}, 1},
		{"max int64", []string{"9223372036854775807"}, 1},
		{"over int64", []string{"99999999999999999999"}, 1},
		{"negative", []string{"-1"}, 1},
		{"text", []string{"soon"}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeWFS(t, func(w http.ResponseWriter, _ *http.Request) {
				for _, v := range tt.header {
					w.Header().Add("Retry-After", v)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			})
			var ue *UpstreamError
			if err := anyForest(f.client()); !errors.As(err, &ue) || ue.StatusCode != 503 {
				t.Fatalf("error = %v", err)
			}
			if f.hits() != tt.wantHits {
				t.Errorf("hits = %d, want %d", f.hits(), tt.wantHits)
			}
		})
	}
}

func TestRetrySucceedsAfterOne503(t *testing.T) {
	var n atomic.Int32
	f := newFakeWFS(t, func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, emptyPage())
	})
	if err := anyForest(f.client()); err != nil {
		t.Fatal(err)
	}
}

func TestTransportFailuresAreBoundedAndRedacted(t *testing.T) {
	for name, tt := range map[string]struct {
		cause error
		calls int
	}{
		"tls":     {x509.UnknownAuthorityError{}, 1},
		"network": {errors.New("dial https://user:hunter2@example.com failed"), 2}, // one bounded retry
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, tt.cause
			})}
			err := anyForest(New(iepnb.NewClient(iepnb.WithHTTPClient(hc), iepnb.WithRetryDelay(0))))
			var ue *UpstreamError
			if !errors.As(err, &ue) || calls != tt.calls {
				t.Fatalf("calls = %d, err = %v", calls, err)
			}
			if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "example.com") {
				t.Errorf("error leaks the cause: %v", err)
			}
		})
	}
	t.Run("corrupt gzip", func(t *testing.T) {
		f := newFakeWFS(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = io.WriteString(w, "this is not a gzip stream")
		})
		if err := anyForest(f.client()); err == nil || f.hits() != 1 {
			t.Fatalf("hits = %d, err = %v", f.hits(), err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		f := newFakeWFS(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := f.client().Forests(ctx, ForestQuery{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestRedirectGuard(t *testing.T) {
	other := httptest.NewServer(replyWith(emptyPage()))
	defer other.Close()
	tests := []struct {
		name   string
		target func(r *http.Request) string
		want   string // "" means the redirect is followed
	}{
		{"same request", func(r *http.Request) string { return r.URL.RequestURI() }, ""},
		{"other origin", func(r *http.Request) string { return other.URL + r.URL.RequestURI() }, "cross-origin"},
		{"other path", func(r *http.Request) string { return "/geoserver/ows?" + r.URL.RawQuery }, "path"},
		{"encoded path", func(r *http.Request) string { return "/geoserver%2Fwfs?" + r.URL.RawQuery }, "path"},
		{"changed query", func(r *http.Request) string {
			return WFSPath + "?" + strings.Replace(r.URL.RawQuery, "count=20", "count=21", 1)
		}, "query"},
		{"dropped query", func(r *http.Request) string { return WFSPath }, "query"},
		{"credentials", func(r *http.Request) string { return "http://u:p@" + r.Host + r.URL.RequestURI() }, "credentials"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redirected := false
			f := newFakeWFS(t, func(w http.ResponseWriter, r *http.Request) {
				if redirected {
					_, _ = io.WriteString(w, emptyPage())
					return
				}
				redirected = true
				w.Header().Set("Location", tt.target(r))
				w.WriteHeader(http.StatusTemporaryRedirect)
			})
			err := anyForest(f.client())
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || f.hits() != 1 {
				t.Fatalf("hits = %d, err = %v", f.hits(), err)
			}
		})
	}
}

func TestBodyCap(t *testing.T) {
	filler := strings.Repeat(" ", 1<<20)
	f := newFakeWFS(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, emptyPage())
		for i := 0; i < 16; i++ {
			_, _ = io.WriteString(w, filler)
		}
	})
	if err := anyForest(f.client()); err == nil || !strings.Contains(err.Error(), "safety limit") {
		t.Fatalf("err = %v", err)
	}
}

func TestWFSExceptionsAreDetectedAndRedacted(t *testing.T) {
	xmlBody := func(text string) string {
		return `<?xml version="1.0" encoding="UTF-8"?><ows:ExceptionReport xmlns:ows="http://www.opengis.net/ows/1.1" version="2.0.0"><ows:Exception exceptionCode="NoApplicableCode"><ows:ExceptionText>` + text + `</ows:ExceptionText></ows:Exception></ows:ExceptionReport>`
	}
	tests := []struct {
		name   string
		status int
		body   string
		want   string
		hidden []string
	}{
		{"xml with status 200", 200, xmlBody("Illegal property name: nope"), "Illegal property name: nope", nil},
		{"json with status 200", 200, `{"version":"2.0.0","exceptions":[{"code":"X","locator":"noLocator","text":"Illegal property name: nope"}]}`, "Illegal property name: nope", nil},
		{"live CQL parser echo", 400, xmlBody("Could not parse CQL filter list.\nEncountered &amp;quot;=&amp;quot; at line 1, column 8.\nWas expecting one of:\n &amp;quot;(&amp;quot; ...\n Parsing : titular = SECRETO."), "Could not parse CQL filter list.", []string{"SECRETO", "Encountered", "&quot;"}},
		{"filter, bbox and token", 200, xmlBody("failed cql_filter=titular ILIKE '%SECRETO%' AND es_mup=1 &amp;amp; bbox=-4.1,40.7 &amp;amp; Bearer tok123"), "failed", []string{"SECRETO", "es_mup", "40.7", "tok123"}},
		{"url with credentials", 500, xmlBody("at https://user:hunter2@internal.example/wfs?cql_filter=x'SECRETO y'"), "at", []string{"hunter2", "internal.example", "SECRETO"}},
		{"bearer split by BiDi rune", 200, `{"exceptions":[{"text":"Bea\u202erer tok123"}]}`, "[REDACTED]", []string{"tok123"}},
		{"java exception with stack frame", 200, xmlBody("java.lang.RuntimeException: org.postgresql.util.PSQLException: FATAL: connection refused user=geo password=hunter2 at org.geoserver.wfs.GetFeature.run(GetFeature.java:123) at java.base/java.lang.Thread.run(Thread.java:840)"), "FATAL: connection refused", []string{"java", "postgresql", "PSQLException", "geo", "hunter2", "GetFeature", "Thread"}},
		{"constructor stack frame", 200, xmlBody("lost connection\n\tat org.geotools.jdbc.Reader.&amp;lt;init&amp;gt;(Reader.java:9)"), "lost connection", []string{"geotools", "Reader"}},
		{"quoted database user", 200, xmlBody("login failed for user \"geo\" and db_user='geo2'"), "login failed", []string{"geo"}},
		{"only a class name", 200, xmlBody("java.lang.NullPointerException"), "no details provided", []string{"java", "Exception"}},
		{"message mentioning at and user stays", 200, xmlBody("invalid value at line 1 for the user parameter"), "invalid value at line 1 for the user parameter", nil},
		{"no text", 200, `{"exceptions":[]}`, "no details provided", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeWFS(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			err := anyForest(f.client())
			var ue *UpstreamError
			if !errors.As(err, &ue) || ue.StatusCode != tt.status || !strings.Contains(ue.Message, tt.want) {
				t.Fatalf("err = %#v", err)
			}
			for _, h := range tt.hidden {
				if strings.Contains(ue.Message, h) {
					t.Errorf("message leaks %q: %s", h, ue.Message)
				}
			}
		})
	}
}

func TestPacerRunsOnlyBeforeValidatedRequests(t *testing.T) {
	f := newFakeWFS(t, replyWith(emptyPage()))
	paced := 0
	c := f.client()
	c = New(c.wfs, WithPacer(func(context.Context) error { paced++; return nil }))
	if _, err := c.Forests(context.Background(), ForestQuery{Name: "a%"}); err == nil || paced != 0 {
		t.Fatalf("invalid input was paced %d times, err = %v", paced, err)
	}
	if _, err := c.Designations(context.Background(), DesignationQuery{}); err != nil || paced != 3 || f.hits() != 3 {
		t.Fatalf("paced = %d, hits = %d, err = %v", paced, f.hits(), err)
	}
	stop := &UpstreamError{Blocked: true, Message: "cooldown"}
	c = New(c.wfs, WithPacer(func(context.Context) error { return stop }))
	if err := anyForest(c); !errors.Is(err, stop) || f.hits() != 3 {
		t.Fatalf("hits = %d, err = %v", f.hits(), err)
	}
}
