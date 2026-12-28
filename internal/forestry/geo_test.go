package forestry

import (
	"math"
	"math/big"
	"strings"
	"testing"
)

func TestParseNearUsesExactBounds(t *testing.T) {
	tests := []struct {
		name, lat, lon string
		want           string // "" means accepted
	}{
		{"madrid", "40.4168", "-3.7038", ""},
		{"corners", "45", "6", ""},
		{"exponent", "4.04e1", "-37e-1", ""},
		// These round to the bound itself in binary64.
		{"just above the north bound", "45.00000000000000000001", "0", "outside"},
		{"just below the south bound", "25.99999999999999999999", "-15", "outside"},
		{"just past the west bound", "28", "-20.00000000000000000001", "outside"},
		{"swapped", "-3.7038", "40.4168", "swapped"},
		{"plus sign", "+40", "-3", "invalid lat"},
		{"leading zero", "040", "-3", "leading zeros"},
		{"comma", "40,4", "-3", "invalid lat"},
		{"nan", "NaN", "-3", "invalid lat"},
		{"json string", `"40"`, "-3", "invalid lat"},
		{"huge exponent", "1e999999999", "-3", "exponent"},
		{"hidden rune", "40\u200b", "-3", "invisible"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseNear(tt.lat, tt.lon, 100)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// ellipsoidalOffset returns the point reached from (lat, lon) in degrees after d meters on a
// normal section, integrated in small steps. It is independent of boundingBox.
func ellipsoidalOffset(lat, lon, azimuth, d float64) (float64, float64) {
	const steps = 200
	phi, lambda, az := lat*math.Pi/180, lon*math.Pi/180, azimuth*math.Pi/180
	ds := d / steps
	for i := 0; i < steps; i++ {
		rates := func(phi, az float64) (float64, float64, float64) {
			w := 1 - wgs84E2*math.Sin(phi)*math.Sin(phi)
			m := wgs84A * (1 - wgs84E2) / math.Pow(w, 1.5)
			n := wgs84A / math.Sqrt(w)
			return math.Cos(az) / m, math.Sin(az) / (n * math.Cos(phi)), math.Sin(az) * math.Tan(phi) / n
		}
		p1, _, a1 := rates(phi, az)
		p2, l2, a2 := rates(phi+p1*ds/2, az+a1*ds/2)
		phi, lambda, az = phi+p2*ds, lambda+l2*ds, az+a2*ds
	}
	return phi * 180 / math.Pi, lambda * 180 / math.Pi
}

func TestBoundingBoxContainsTheWholeCircle(t *testing.T) {
	for _, lat := range []float64{26, 28.1, 36.7, 40.4168, 45} {
		for _, lon := range []float64{-20, -3.7038, 0, 6} {
			for _, radius := range []int{1, 1000, MaxRadiusM} {
				b := boundingBox(Near{Lat: lat, Lon: lon, RadiusM: radius})
				for az := 0.0; az < 360; az += 7.5 {
					y, x := ellipsoidalOffset(lat, lon, az, float64(radius))
					if x*1e7 < float64(b[0]) || y*1e7 < float64(b[1]) || x*1e7 > float64(b[2]) || y*1e7 > float64(b[3]) {
						t.Fatalf("point at azimuth %v, %d m from (%v, %v) is outside %v", az, radius, lat, lon, b)
					}
				}
				// The box must stay tight as well: at most 2% wider than the radius, plus rounding.
				north := float64(b[3])/1e7 - lat
				if limit := float64(radius)/110500*1.02 + 2e-7; north > limit {
					t.Errorf("box is too wide: %v degrees for %d m", north, radius)
				}
			}
		}
	}
}

func TestScaleE7RoundsOutwardExactly(t *testing.T) {
	for _, v := range []float64{-3.7038, 40.4168, 0.1, -19.99999995, 26} {
		exact := new(big.Rat).Mul(new(big.Rat).SetFloat64(v), big.NewRat(10_000_000, 1))
		if lo := big.NewRat(scaleE7(v, 0, false), 1); lo.Cmp(exact) > 0 {
			t.Errorf("lower bound of %v undershoots", v)
		}
		if hi := big.NewRat(scaleE7(v, 0, true), 1); hi.Cmp(exact) < 0 {
			t.Errorf("upper bound of %v undershoots", v)
		}
	}
	for v, want := range map[int64]string{-5: "-0.0000005", 407864925: "40.7864925", 0: "0.0000000", -200000000: "-20.0000000"} {
		if got := formatE7(v); got != want {
			t.Errorf("formatE7(%d) = %q, want %q", v, got, want)
		}
	}
}

func TestPlaceLookup(t *testing.T) {
	for in, want := range map[string]string{"28": "28", "MADRID": "28", "avila": "05", "Vizcaya": "48", "araba/alava": "01", "santa cruz  de tenerife": "38", "La Coruña": "15"} {
		if p, err := lookupProvince(in); err != nil || p.code != want {
			t.Errorf("lookupProvince(%q) = %q, %v; want %q", in, p.code, err, want)
		}
	}
	for in, want := range map[string]string{"Euskadi": "21", "comunidad valenciana": "52", "Castilla-La Mancha": "42", "principado de asturias": "12"} {
		if r, err := lookupRegion(in); err != nil || r.code != want {
			t.Errorf("lookupRegion(%q) = %q, %v; want %q", in, r.code, err, want)
		}
	}
	if len(provinces) != 52 {
		t.Errorf("provinces = %d", len(provinces))
	}
	if got := stripAccents("Güímar Ñuñoa n\u0303 Lluçà"); got != "Guimar Nunoa n Lluca" {
		t.Errorf("stripAccents = %q", got)
	}
}
