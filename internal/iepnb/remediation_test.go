package iepnb

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// H01: Padded live ENP codes (ES422001 / ES802001) use strTrim in CQL and round-trip cleanly alongside numeric aliases.
func TestH01SiteLookupUsesStrTrimAndRoundTripsPaddedCodes(t *testing.T) {
	t.Run("ENP padded id_ref_es matches via strTrim", func(t *testing.T) {
		var sawCQL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawCQL = r.URL.Query().Get("cql_filter")
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(sawCQL, "strTrim(id_ref_es)='ES422001'") {
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp_2024.1452","geometry":null,"properties":{"id":1452,"id_ref":"4750","id_ref_es":"ES422001 ","nombre":"Tablas de Daimiel","figura":"Parque Nacional","ambito":"Terrestre","es_enp":true}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := c.GetSite(context.Background(), SiteLookupOptions{Code: "ES422001", Dataset: "enp"})
		if err != nil {
			t.Fatalf("expected ES422001 match, got err=%v (cql=%q)", err, sawCQL)
		}
		if res.Count != 1 || res.Matches[0].SiteCode != "ES422001" || res.Matches[0].IDRef != "4750" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("ENP numeric alias id_ref matches alongside padded id_ref_es", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cql := r.URL.Query().Get("cql_filter")
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/geoserver/ENP/wfs" && strings.Contains(cql, "strTrim(id_ref)='389013'") {
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp_2024.962","geometry":null,"properties":{"id":962,"id_ref":"389013","id_ref_es":"ES702001","nombre":"El Teide","figura":"Parque Nacional","es_enp":true}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := c.GetSite(context.Background(), SiteLookupOptions{Code: "389013"})
		if err != nil {
			t.Fatalf("expected numeric alias 389013 match, got %v", err)
		}
		if res.Count != 1 || res.Matches[0].IDRefES != "ES702001" {
			t.Fatalf("unexpected match: %+v", res)
		}
	})
}

// H02: Exact site lookup verifies every returned row matches requested code and layer, failing as UpstreamError on mismatch.
func TestH02GetSiteRejectsMismatchedOrUnverifiableRows(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "wrong site code in both id_ref and id_ref_es",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000023","id_ref_es":"ES0000023","nombre":"L'Albufera"}}]}`,
		},
		{
			name: "null properties unverifiable",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":null}]}`,
		},
		{
			name: "missing identifier properties",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"nombre":"Doñana"}}]}`,
		},
		{
			name: "mixed matching and unrelated rows",
			body: `{"type":"FeatureCollection","numberMatched":2,"numberReturned":2,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana"}},{"type":"Feature","id":"rn2000_2024.2","geometry":null,"properties":{"id_ref":"ES0000023","nombre":"L'Albufera"}}]}`,
		},
		{
			name: "foreign layer feature returned on rn2000 endpoint",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp_2024.962","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana","es_enp":true}}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			_, err := c.GetSite(context.Background(), SiteLookupOptions{Code: "ES0000024", Dataset: "rn2000"})
			var up *UpstreamError
			if !errors.As(err, &up) {
				t.Fatalf("expected *UpstreamError, got %T: %v", err, err)
			}
			var nf *NotFoundError
			if errors.As(err, &nf) {
				t.Fatalf("must never fabricate NotFoundError on mismatch: %v", err)
			}
		})
	}
}

// H03: Noncanonical case aliases of reserved GeoJSON/WFS members are rejected across every scope (including clipped records), while foreign members remain allowed.
func TestH03CaseVariantsOfReservedGeoJSONMembersRejected(t *testing.T) {
	rejectCases := []struct {
		name string
		body string
	}{
		{
			name: "top-level NumberMatched and Features case aliases hiding positive data",
			body: `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"NumberMatched":1,"Features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024"}}]}`,
		},
		{
			name: "top-level Type case alias",
			body: `{"type":"FeatureCollection","Type":"Bogus","numberMatched":0,"numberReturned":0,"features":[]}`,
		},
		{
			name: "link Rel case alias",
			body: `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"links":[{"Rel":"next","href":"https://iepnb.gob.es/next"}]}`,
		},
		{
			name: "feature Geometry case alias",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":null,"Geometry":{"type":"Point","coordinates":[0,0]},"properties":{}}]}`,
		},
		{
			name: "property ID_REF case alias",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":null,"properties":{"id_ref":"ES0000024","ID_REF":"ES0000023"}}]}`,
		},
		{
			name: "property case alias in clipped feature beyond maxRetain",
			body: `{"type":"FeatureCollection","numberMatched":2,"numberReturned":2,"features":[{"type":"Feature","id":"f1","geometry":null,"properties":{"id_ref":"ES0000024"}},{"type":"Feature","id":"f2","geometry":null,"properties":{"ID_REF":"ES0000023"}}]}`,
		},
		{
			name: "geometry Coordinates case alias",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"type":"Point","coordinates":[-3.7,40.4],"Coordinates":[0,0]},"properties":{}}]}`,
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseFeatureCollectionStrict(context.Background(), []byte(tc.body), "test", 1); err == nil {
				t.Fatalf("expected case variant rejection for %s", tc.name)
			}
		})
	}

	t.Run("legitimate foreign extension members remain allowed", func(t *testing.T) {
		body := `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"customExt":42,"features":[{"type":"Feature","id":"f1","geometry":null,"extraFeatureMeta":"ok","properties":{"id_ref":"ES0000024","customProp":"value"}}]}`
		if _, err := parseFeatureCollectionStrict(context.Background(), []byte(body), "test", 10); err != nil {
			t.Fatalf("unexpected error for legitimate foreign members: %v", err)
		}
	})
}

// M01: Contradictory totalFeatures vs numberMatched and malformed links never certify a negative.
func TestM01ContradictoryCountsAndMalformedLinksRejected(t *testing.T) {
	t.Run("GetSite rejects empty page with contradictory totalFeatures", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"totalFeatures":7,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.GetSite(context.Background(), SiteLookupOptions{Code: "ES9999999", Dataset: "rn2000"})
		var up *UpstreamError
		if !errors.As(err, &up) {
			t.Fatalf("expected *UpstreamError for totalFeatures conflict, got %T: %v", err, err)
		}
	})

	t.Run("CheckPoint never certifies false on contradictory totalFeatures", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"totalFeatures":8,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := c.CheckPoint(context.Background(), CheckPointOptions{Lat: 39.47, Lon: -0.37, ToleranceM: 10, Limit: 10})
		if err == nil && res != nil && res.HasProtectedMatches != nil && !*res.HasProtectedMatches {
			t.Fatalf("CheckPoint must not certify false on contradictory totalFeatures: %+v", res)
		}
	})

	t.Run("malformed links array elements or rel type rejected", func(t *testing.T) {
		for _, body := range []string{
			`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"links":[{"rel":["next"]}]}`,
			`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"links":[1]}`,
			`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"links":[{"rel":"next","href":123}]}`,
		} {
			if _, err := parseFeatureCollectionStrict(context.Background(), []byte(body), "test", 10); err == nil {
				t.Fatalf("expected malformed links rejection for %s", body)
			}
		}
	})
}

// M02: GeoJSON geometry validation requires geometry member and validates geometry shapes per RFC 7946.
func TestM02GeoJSONGeometryStructuralValidation(t *testing.T) {
	badBodies := []struct {
		name string
		body string
	}{
		{
			name: "missing geometry member",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","properties":{}}]}`,
		},
		{
			name: "Point without coordinates",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"type":"Point"},"properties":{}}]}`,
		},
		{
			name: "Point with single number coordinate",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"type":"Point","coordinates":[1]},"properties":{}}]}`,
		},
		{
			name: "MultiPolygon with string coordinates",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"type":"MultiPolygon","coordinates":"bad"},"properties":{}}]}`,
		},
		{
			name: "GeometryCollection without geometries",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"type":"GeometryCollection"},"properties":{}}]}`,
		},
		{
			name: "GeometryCollection with invalid child geometry",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"type":"GeometryCollection","geometries":[{"type":"Point"}]},"properties":{}}]}`,
		},
	}

	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseFeatureCollectionStrict(context.Background(), []byte(tc.body), "test", 10); err == nil {
				t.Fatalf("expected geometry validation failure for %s", tc.name)
			}
		})
	}

	goodBodies := []struct {
		name string
		body string
	}{
		{
			name: "explicit null geometry",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":null,"properties":{}}]}`,
		},
		{
			name: "valid Point with coordinates before type",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"coordinates":[-3.7,40.4],"type":"Point"},"properties":{}}]}`,
		},
		{
			name: "valid MultiPolygon",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"type":"MultiPolygon","coordinates":[[[[-3.7,40.4],[-3.6,40.4],[-3.6,40.5],[-3.7,40.4]]]]},"properties":{}}]}`,
		},
		{
			name: "valid GeometryCollection",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":{"type":"GeometryCollection","geometries":[{"type":"Point","coordinates":[-3.7,40.4]}]},"properties":{}}]}`,
		},
	}
	for _, tc := range goodBodies {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseFeatureCollectionStrict(context.Background(), []byte(tc.body), "test", 10); err != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, err)
			}
		})
	}
}

// M03: Search and screening validate filter fidelity, layer identity, duplicate feature IDs, and surface status contradictions.
func TestM03SearchAndScreeningContradictionChecks(t *testing.T) {
	t.Run("RN2000 search rejects row violating type/scope/query filters", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000023","nombre":"L'Albufera","figura":"A","ambito":"Marino"}}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Query: "Doñana", Type: "C", Scope: "Terrestre"})
		var up *UpstreamError
		if !errors.As(err, &up) {
			t.Fatalf("expected *UpstreamError on filter mismatch, got %T: %v", err, err)
		}
	})

	t.Run("ENP search rejects row violating designation filter", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp_2024.962","geometry":null,"properties":{"id_ref_es":"ES702001","nombre":"El Teide","figura":"Parque Nacional","ambito":"Terrestre"}}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.SearchENP(context.Background(), SearchENPOptions{Designation: "Reserva Natural"})
		var up *UpstreamError
		if !errors.As(err, &up) {
			t.Fatalf("expected *UpstreamError on ENP designation mismatch, got %T: %v", err, err)
		}
	})

	t.Run("CheckPoint rejects foreign layer feature returned for RN2000", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"enp_2024.962","geometry":null,"properties":{"id_ref_es":"ES702001","nombre":"El Teide","es_enp":true}}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.CheckPoint(context.Background(), CheckPointOptions{Lat: 28.2724, Lon: -16.6425, ToleranceM: 10, Limit: 10})
		var up *UpstreamError
		if !errors.As(err, &up) {
			t.Fatalf("expected *UpstreamError when RN2000 returns enp_2024 feature, got %T: %v", err, err)
		}
	})

	t.Run("duplicate feature ID within one layer response rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":2,"numberReturned":2,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana"}},{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana"}}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Query: "Doñana"})
		var up *UpstreamError
		if !errors.As(err, &up) {
			t.Fatalf("expected *UpstreamError on duplicate feature ID, got %T: %v", err, err)
		}
	})

	t.Run("inactive or contradictory membership flags surface warnings", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/geoserver/RN2000/wfs" {
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana","dado_de_baja":1,"es_rn2000":false}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := c.CheckPoint(context.Background(), CheckPointOptions{Lat: 37.0, Lon: -6.45, ToleranceM: 10, Limit: 10})
		if err != nil {
			t.Fatalf("CheckPoint error: %v", err)
		}
		joined := strings.Join(res.Warnings, " | ")
		if !strings.Contains(joined, "decommissioned") || !strings.Contains(joined, "es_rn2000=false") {
			t.Fatalf("expected status contradiction warnings, got: %v", res.Warnings)
		}
	})
}

// M04: Java array identity scrubbing removes punctuation-adjacent artifacts without erasing real text like [Lago]@Centro.
func TestM04JavaArrayScrubbingPrecision(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "[Ljava.lang.String;@1a2a6fd0", want: ""},
		{in: "Site [Ljava.lang.String;@abc123.", want: "Site ."},
		{in: "ids=[Ljava.lang.Integer;@beef", want: "ids="},
		{in: "[Ljava.lang.String;@2abc]", want: "]"},
		{in: "[Lago]@Centro", want: "[Lago]@Centro"},
		{in: "Parque [Lago]@Centro Norte", want: "Parque [Lago]@Centro Norte"},
		{in: "[[I@deadbeef", want: ""},
	}
	for _, tc := range tests {
		got := scrubWFSString(tc.in)
		if got != tc.want {
			t.Errorf("scrubWFSString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// M05: OWS diagnostic redaction normalizes before redacting and strips apostrophe queries, BiDi-split URLs, scheme-relative URLs, and full bboxes.
func TestM05OWSDiagnosticRedactionNoCanaryLeaks(t *testing.T) {
	cases := []struct {
		name   string
		status int
		xml    string
	}{
		{
			name:   "HTTP 200 apostrophe query canary",
			status: http.StatusOK,
			xml:    `<ows:ExceptionReport><ows:Exception><ows:ExceptionText>Bad query https://audit.invalid/wfs?cql_filter=nombre='CANARY'</ows:ExceptionText></ows:Exception></ows:ExceptionReport>`,
		},
		{
			name:   "HTTP 400 BiDi-split URL canary",
			status: http.StatusBadRequest,
			xml:    `<ows:ExceptionReport><ows:Exception><ows:ExceptionText>Fault at https:/&#x202e;/audit.invalid/path/CANARY</ows:ExceptionText></ows:Exception></ows:ExceptionReport>`,
		},
		{
			name:   "HTTP 200 scheme-relative URL canary",
			status: http.StatusOK,
			xml:    `<ows:ExceptionReport><ows:Exception><ows:ExceptionText>Redirect //audit.invalid/path/CANARY failed</ows:ExceptionText></ows:Exception></ows:ExceptionReport>`,
		},
		{
			name:   "HTTP 400 bbox coordinates canary",
			status: http.StatusBadRequest,
			xml:    `<ows:ExceptionReport><ows:Exception><ows:ExceptionText>Invalid bbox=CANARY,10.43,20.0,33.0,CRS:84 parameter</ows:ExceptionText></ows:Exception></ows:ExceptionReport>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.xml))
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			_, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1})
			if err == nil {
				t.Fatal("expected error")
			}
			msg := err.Error()
			for _, leak := range []string{"CANARY", "audit.invalid", "10.43", "20.0", "33.0"} {
				if strings.Contains(msg, leak) {
					t.Fatalf("OWS diagnostic leaked %q in %q", leak, msg)
				}
			}
		})
	}
}

// M06: Redirect guard rejects percent-encoded route separators while allowing plain trailing slash.
func TestM06RedirectRejectsEncodedSlashes(t *testing.T) {
	for _, target := range []string{
		"/geoserver%2FRN2000/wfs",
		"/geoserver/RN2000/wfs%2f",
		"/geoserver/RN2000/wfs%2F",
	} {
		t.Run(target, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					w.Header().Set("Location", target+"?"+r.URL.RawQuery)
					w.WriteHeader(http.StatusFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			if _, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1}); err == nil {
				t.Fatalf("expected encoded-slash redirect %q to be blocked", target)
			}
			if hits.Load() != 1 {
				t.Fatalf("expected 1 hit (redirect blocked before 2nd GET), got %d", hits.Load())
			}
		})
	}
}

// M11: SourceInfo accurately names IEPNB and includes CC BY 4.0 link.
func TestM11SourceInfoAttributionAndLicenseURL(t *testing.T) {
	c := NewClient()
	res := c.ListLayers()
	if !strings.Contains(res.Source.Name, "Inventario") || !strings.Contains(res.Source.Name, "IEPNB") {
		t.Fatalf("Source.Name must expand IEPNB accurately: %q", res.Source.Name)
	}
	if strings.Contains(res.Source.Name, "Banco de Datos de la Naturaleza (IEPNB)") {
		t.Fatalf("Source.Name must not equate IEPNB with Banco de Datos de la Naturaleza: %q", res.Source.Name)
	}
	if !strings.Contains(res.Source.License, "CC BY 4.0") && !strings.Contains(res.Source.License, "CC-BY 4.0") {
		t.Fatalf("missing CC BY 4.0 license label: %q", res.Source.License)
	}
	b, _ := json.Marshal(res.Source)
	if !strings.Contains(string(b), "https://creativecommons.org/licenses/by/4.0/") {
		t.Fatalf("Source JSON missing license URL: %s", string(b))
	}
}

// M12: WGS 84 ellipsoidal bounding box never undershoots requested distance on meridian or parallel.
func TestM12ComputeWGS84BBoxNoEllipsoidalUndershoot(t *testing.T) {
	const (
		a  = 6378137.0
		f  = 1.0 / 298.257223563
		e2 = f * (2.0 - f)
	)
	meridianRadius := func(latRad float64) float64 {
		s := math.Sin(latRad)
		return a * (1.0 - e2) / math.Pow(1.0-e2*s*s, 1.5)
	}
	meridianArc := func(lat1Deg, lat2Deg float64) float64 {
		// Simpson integration over 100 steps
		const n = 100
		r1 := lat1Deg * math.Pi / 180.0
		r2 := lat2Deg * math.Pi / 180.0
		h := (r2 - r1) / n
		sum := meridianRadius(r1) + meridianRadius(r2)
		for i := 1; i < n; i++ {
			w := 2.0
			if i%2 == 1 {
				w = 4.0
			}
			sum += w * meridianRadius(r1+float64(i)*h)
		}
		return math.Abs(sum * h / 3.0)
	}
	parallelRadius := func(latDeg float64) float64 {
		r := latDeg * math.Pi / 180.0
		s := math.Sin(r)
		n := a / math.Sqrt(1.0-e2*s*s)
		return n * math.Cos(r)
	}

	for _, lat := range []float64{26.0, 28.2724, 37.0, 40.4168, 45.0} {
		for _, dist := range []float64{1, 10, 500, 5000} {
			bbox := ComputeWGS84BBox(lat, -16.6425, dist)
			northM := meridianArc(lat, bbox[3])
			southM := meridianArc(bbox[1], lat)
			if northM < dist {
				t.Errorf("lat=%v dist=%v: north meridian %.4fm undershot requested %.4fm", lat, dist, northM, dist)
			}
			if southM < dist {
				t.Errorf("lat=%v dist=%v: south meridian %.4fm undershot requested %.4fm", lat, dist, southM, dist)
			}
			// Check east/west arc at northernmost latitude in box (shortest parallel)
			pRad := parallelRadius(bbox[3])
			westM := (-16.6425 - bbox[0]) * math.Pi / 180.0 * pRad
			eastM := (bbox[2] - (-16.6425)) * math.Pi / 180.0 * pRad
			if westM < dist || eastM < dist {
				t.Errorf("lat=%v dist=%v: parallel arc west=%.4fm east=%.4fm undershot %.4fm", lat, dist, westM, eastM, dist)
			}
		}
	}
}

// L01: Impossible negative optional attributes are omitted with warning rather than preserved.
func TestL01ImpossibleOptionalNumericValuesOmittedWithWarning(t *testing.T) {
	raw := []rawFeature{{
		ID: "enp_2024.1",
		Properties: map[string]rawProp{
			"id_ref_es":     {kind: propString, str: "ES702001"},
			"nombre":        {kind: propString, str: "El Teide"},
			"superficie_ha": {kind: propNumber, num: "-3.5"},
			"anio_alta":     {kind: propNumber, num: "-1"},
			"epsg_origen":   {kind: propNumber, num: "-42"},
		},
	}}
	sites, warnings := normalizeSiteFeatures(enpLayer, raw)
	if len(sites) != 1 {
		t.Fatalf("expected 1 site, got %d", len(sites))
	}
	if sites[0].AreaHA != nil || sites[0].DesignatedYear != nil || sites[0].SourceEPSG != nil {
		t.Fatalf("impossible negative optional fields must be omitted: area=%v year=%v epsg=%v", sites[0].AreaHA, sites[0].DesignatedYear, sites[0].SourceEPSG)
	}
	if len(warnings) == 0 {
		t.Fatal("expected warning for impossible optional numeric values")
	}
}

// L02: Completeness diagnostics distinguish positive empty page, next link, and max-limit ceiling.
func TestL02CompletenessDiagnosticsAccurate(t *testing.T) {
	t.Run("GetSite positive numberMatched with empty page does not claim omitted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":2,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.GetSite(context.Background(), SiteLookupOptions{Code: "ES9999999", Dataset: "rn2000"})
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "omitted numberMatched") {
			t.Fatalf("diagnostic contradicted payload by claiming numberMatched was omitted: %q", err.Error())
		}
	})

	t.Run("Search at max limit 200 suggests narrower filters instead of increasing --limit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":500,"numberReturned":1,"features":[{"type":"Feature","id":"rn2000_2024.1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana"}}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: MaxSearchLimit})
		if err != nil {
			t.Fatalf("SearchRN2000: %v", err)
		}
		joined := strings.Join(res.Warnings, " | ")
		if strings.Contains(joined, "increase --limit") {
			t.Fatalf("warning at max limit 200 must not tell user to increase --limit: %q", joined)
		}
	})
}

// L03: Copied official names with parentheses and NFD combining diacritics work; punctuation-only site codes and Hangul Filler are rejected.
func TestL03OfficialNamesParenthesesDiacriticsAndCodeValidation(t *testing.T) {
	for _, good := range []string{
		"Els Alforins (ZEPA)",
		"Plan Especial de Protección (PEIN)",
		"Zona de Importancia Comunitaria ZIC (ZEPA/ZEC)",
		"Don\u0303ana",
	} {
		if _, err := ValidateCQLSearchText(good, "query"); err != nil {
			t.Errorf("expected official name %q to be accepted, got %v", good, err)
		}
	}

	for _, bad := range []string{
		"\u3164",
		"   \u3164   ",
		"()",
		"\u0303",
	} {
		if got, err := ValidateCQLSearchText(bad, "query"); err == nil {
			t.Errorf("expected visually empty/punctuation query %q to be rejected, got %q", bad, got)
		}
	}

	for _, badCode := range []string{"__", "--", "_-_"} {
		if got, err := NormalizeSiteCode(badCode); err == nil {
			t.Errorf("expected uninformative site code %q to be rejected, got %q", badCode, got)
		}
	}
}

// L04: WFS JSON rejects escaped lone UTF-16 surrogates and enforces consistent container depth for empty vs non-empty arrays.
func TestL04WFSLoneSurrogatesAndConsistentDepth(t *testing.T) {
	t.Run("lone surrogate in value and key rejected", func(t *testing.T) {
		for _, body := range []string{
			`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":null,"properties":{"nombre":"Site\uD800"}}]}`,
			`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":null,"properties":{"bad\uD800key":"v"}}]}`,
		} {
			if _, err := parseFeatureCollectionStrict(context.Background(), []byte(body), "test", 10); err == nil {
				t.Fatalf("expected lone surrogate rejection for %s", body)
			}
		}
	})

	t.Run("root plus 64 arrays rejected consistently whether empty or non-empty", func(t *testing.T) {
		empty65 := `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"ext":` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + `}`
		val65 := `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"ext":` + strings.Repeat("[", 64) + `1` + strings.Repeat("]", 64) + `}`
		if _, err := parseFeatureCollectionStrict(context.Background(), []byte(empty65), "test", 10); err == nil {
			t.Fatal("expected root + 64 empty arrays (65 containers) to fail depth cap")
		}
		if _, err := parseFeatureCollectionStrict(context.Background(), []byte(val65), "test", 10); err == nil {
			t.Fatal("expected root + 64 arrays with scalar (65 containers) to fail depth cap")
		}

		empty64 := `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"ext":` + strings.Repeat("[", 63) + strings.Repeat("]", 63) + `}`
		val64 := `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[],"ext":` + strings.Repeat("[", 63) + `1` + strings.Repeat("]", 63) + `}`
		if _, err := parseFeatureCollectionStrict(context.Background(), []byte(empty64), "test", 10); err != nil {
			t.Fatalf("expected root + 63 empty arrays (64 containers) to pass, got %v", err)
		}
		if _, err := parseFeatureCollectionStrict(context.Background(), []byte(val64), "test", 10); err != nil {
			t.Fatalf("expected root + 63 arrays with scalar (64 containers) to pass, got %v", err)
		}
	})
}

// L05: Permanent TLS verification errors and corrupt gzip streams perform zero retries.
func TestL05PermanentFailuresNotRetried(t *testing.T) {
	t.Run("untrusted TLS certificate performs zero retries", func(t *testing.T) {
		var handshakes atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		// Wrap DialTLS or count via custom RoundTripper/Server? Even simpler: inspect server TLS GetConfigForClient or wrap transport.
		// Using default client against httptest.NewTLSServer triggers x509.UnknownAuthorityError.
		// Count calls by injecting a RoundTripper wrapper around a fresh default transport.
		baseTr := http.DefaultTransport.(*http.Transport).Clone()
		counting := &countingRoundTripper{base: baseTr, count: &handshakes}
		c := NewClient(WithBaseURL(srv.URL), WithHTTPClient(&http.Client{Transport: counting}), WithRetryDelay(0))
		if _, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1}); err == nil {
			t.Fatal("expected TLS verification error")
		}
		if handshakes.Load() != 1 {
			t.Fatalf("expected 1 attempt (zero retries) on untrusted TLS cert, got %d", handshakes.Load())
		}
	})

	t.Run("corrupt gzip stream performs zero retries", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			// Write invalid gzip bytes (valid magic header but corrupt body, or completely invalid header)
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			_, _ = gz.Write([]byte(`{"type":"FeatureCollection"}`))
			_ = gz.Close()
			corrupt := buf.Bytes()
			corrupt[len(corrupt)-1] ^= 0xff // break CRC/trailer
			_, _ = w.Write(corrupt)
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := c.SearchRN2000(context.Background(), SearchRN2000Options{Limit: 1}); err == nil {
			t.Fatal("expected corrupt gzip error")
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 GET (zero retries) on corrupt gzip stream, got %d", hits.Load())
		}
	})
}

type countingRoundTripper struct {
	base  http.RoundTripper
	count *atomic.Int32
}

func (c *countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	c.count.Add(1)
	return c.base.RoundTrip(req)
}

// L06: CheckPointResult avoids reusing in_protected_bbox_matches with two different wire types.
func TestL06NoWireTypeCollisionOnCheckPointResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	res, err := c.CheckPoint(context.Background(), CheckPointOptions{Lat: 39.47, Lon: -0.37, ToleranceM: 10, Limit: 10})
	if err != nil {
		t.Fatalf("CheckPoint: %v", err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if _, exists := m["in_protected_bbox_matches"]; exists {
		t.Fatalf("top-level CheckPointResult must not reuse in_protected_bbox_matches as an integer: %s", string(b))
	}
	if _, exists := m["matched_layer_count"]; !exists {
		t.Fatalf("top-level CheckPointResult missing matched_layer_count: %s", string(b))
	}
}
