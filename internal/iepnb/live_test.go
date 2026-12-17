package iepnb

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func requireLive(t *testing.T) {
	t.Helper()
	if os.Getenv("NATURA2000_LIVE") != "1" {
		t.Skip("set NATURA2000_LIVE=1 to run live IEPNB GeoServer WFS integration tests")
	}
}

func TestLiveSiteDonana(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	c := NewClient()
	res, err := c.GetSite(ctx, SiteLookupOptions{Code: "ES0000024"})
	if err != nil {
		t.Fatalf("GetSite(ES0000024): %v", err)
	}
	if res.Count < 1 {
		t.Fatalf("expected at least 1 match for ES0000024, got %d", res.Count)
	}
	foundRN2000 := false
	for _, m := range res.Matches {
		if m.Dataset == "rn2000" && strings.Contains(m.Name, "Doñana") {
			foundRN2000 = true
		}
		if strings.Contains(m.Description, "[Ljava.lang.") || strings.Contains(m.SourceReference, "[Ljava.lang.") {
			t.Fatalf("Java array serialization artifact leaked in site record: %+v", m)
		}
	}
	if !foundRN2000 {
		t.Fatalf("expected RN2000 Doñana match in %+v", res.Matches)
	}
}

func TestLiveSiteElTeideENP(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	c := NewClient()
	res, err := c.GetSite(ctx, SiteLookupOptions{Code: "ES702001", Dataset: "enp"})
	if err != nil {
		t.Fatalf("GetSite(ES702001, enp): %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("expected 1 ENP match for ES702001, got %d", res.Count)
	}
	m := res.Matches[0]
	if !strings.Contains(m.Name, "Teide") || !strings.Contains(m.Designation, "Parque Nacional") {
		t.Fatalf("unexpected El Teide ENP record: %+v", m)
	}
}

func TestLiveSiteNotFound(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	c := NewClient()
	_, err := c.GetSite(ctx, SiteLookupOptions{Code: "ES9999999"})
	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("expected *NotFoundError for ES9999999, got %T: %v", err, err)
	}
}

func TestLiveCheckPointMadridAndValencia(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	c := NewClient()

	madrid, err := c.CheckPoint(ctx, CheckPointOptions{Lat: 40.4168, Lon: -3.7038, ToleranceM: 10, Limit: 20})
	if err != nil {
		t.Fatalf("CheckPoint(Madrid): %v", err)
	}
	if len(madrid.Layers) != 2 {
		t.Fatalf("expected 2 layers, got %d", len(madrid.Layers))
	}
	if madrid.HasProtectedMatches == nil {
		t.Fatalf("expected determinate HasProtectedMatches for Madrid, got nil (warnings=%v)", madrid.Warnings)
	}

	valencia, err := c.CheckPoint(ctx, CheckPointOptions{Lat: 39.4702, Lon: -0.3768, ToleranceM: 10, Limit: 20})
	if err != nil {
		t.Fatalf("CheckPoint(Valencia): %v", err)
	}
	if valencia.HasProtectedMatches == nil || *valencia.HasProtectedMatches {
		t.Fatalf("expected verified 0 bbox matches for Valencia center, got %v (matched=%v)", valencia.HasProtectedMatches, valencia.MatchedLayers)
	}
}

func TestLiveSearchRN2000AndENP(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	c := NewClient()
	rn, err := c.SearchRN2000(ctx, SearchRN2000Options{Query: "Doñana", Type: "both", Limit: 5})
	if err != nil {
		t.Fatalf("SearchRN2000: %v", err)
	}
	if rn.Shown < 1 {
		t.Fatalf("expected >=1 RN2000 Doñana match, got %d", rn.Shown)
	}

	enp, err := c.SearchENP(ctx, SearchENPOptions{Designation: "Parque Nacional", Limit: 5})
	if err != nil {
		t.Fatalf("SearchENP: %v", err)
	}
	if enp.Shown < 1 || enp.NumberMatched == nil || *enp.NumberMatched < 15 {
		t.Fatalf("expected >=15 Spanish National Parks in ENP, got shown=%d matched=%v", enp.Shown, enp.NumberMatched)
	}
}
