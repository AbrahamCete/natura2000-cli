package forestry

import (
	"fmt"
	"math"
	"math/big"

	"github.com/AbrahamCete/natura2000-cli/internal/safe"
)

const (
	spainMinLat, spainMaxLat = 26, 45
	spainMinLon, spainMaxLon = -20, 6

	wgs84A  = 6378137.0
	wgs84E2 = 6.69437999014e-3

	// bboxSafety absorbs floating-point error in the trigonometry below. At the largest
	// radius it widens the box by less than a millimetre.
	bboxSafety = 1 + 1e-9
)

// ParseNear validates decimal tokens against the Spain bounds exactly, before any rounding to
// float64, so that a value just outside a bound is never accepted.
func ParseNear(rawLat, rawLon string, radiusM int) (*Near, error) {
	lat, err := parseCoordinate(rawLat, "lat")
	if err != nil {
		return nil, err
	}
	lon, err := parseCoordinate(rawLon, "lon")
	if err != nil {
		return nil, err
	}
	if err := checkSpainBounds(lat, lon); err != nil {
		return nil, err
	}
	latF, err := ratToFloat(lat)
	if err != nil {
		return nil, &ValidationError{Message: "invalid lat: " + err.Error()}
	}
	lonF, err := ratToFloat(lon)
	if err != nil {
		return nil, &ValidationError{Message: "invalid lon: " + err.Error()}
	}
	near := &Near{Lat: latF, Lon: lonF, RadiusM: radiusM}
	return near, validateNear(near)
}

func parseCoordinate(raw, name string) (*big.Rat, error) {
	if safe.HasInvalidInput(raw) {
		return nil, &ValidationError{Message: name + " contains invalid UTF-8, control, or invisible characters"}
	}
	r, err := parseDecimalRat(raw)
	if err != nil {
		return nil, &ValidationError{Message: fmt.Sprintf("invalid %s: %v", name, err)}
	}
	return r, nil
}

func within(r *big.Rat, lo, hi int64) bool {
	return r.Cmp(big.NewRat(lo, 1)) >= 0 && r.Cmp(big.NewRat(hi, 1)) <= 0
}

func checkSpainBounds(lat, lon *big.Rat) error {
	if within(lat, spainMinLat, spainMaxLat) && within(lon, spainMinLon, spainMaxLon) {
		return nil
	}
	msg := fmt.Sprintf("coordinates are outside the Spain bounds (lat [%d, %d], lon [%d, %d])", spainMinLat, spainMaxLat, spainMinLon, spainMaxLon)
	if within(lon, spainMinLat, spainMaxLat) && within(lat, spainMinLon, spainMaxLon) {
		msg += "; lat and lon appear to be swapped"
	}
	return &ValidationError{Message: msg}
}

func validateNear(n *Near) error {
	for _, v := range []float64{n.Lat, n.Lon} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return &ValidationError{Message: "coordinates must be finite numbers"}
		}
	}
	if err := checkSpainBounds(new(big.Rat).SetFloat64(n.Lat), new(big.Rat).SetFloat64(n.Lon)); err != nil {
		return err
	}
	if n.RadiusM < 1 || n.RadiusM > MaxRadiusM {
		return &ValidationError{Message: fmt.Sprintf("radius must be between 1 and %d meters", MaxRadiusM)}
	}
	return nil
}

// boundingBox returns [min_lon, min_lat, max_lon, max_lat] in units of 1e-7 degrees. The box
// contains every point within the radius on the WGS 84 ellipsoid: each half-width uses the
// smallest radius of curvature inside the box, and every edge is rounded outward.
func boundingBox(n Near) [4]int64 {
	const deg = 180 / math.Pi
	d := float64(n.RadiusM) * bboxSafety
	absLat := math.Abs(n.Lat) / deg

	// The meridional radius grows with latitude, so its minimum is at the equatorward edge.
	// Dividing by its value at the equator gives a safe bound for where that edge can be.
	meridional := func(lat float64) float64 {
		s := math.Sin(lat)
		return wgs84A * (1 - wgs84E2) / math.Pow(1-wgs84E2*s*s, 1.5)
	}
	lowLat := math.Max(0, absLat-d/meridional(0))
	dLat := d / meridional(lowLat)

	// The radius of a parallel shrinks with latitude, so its minimum is at the poleward edge.
	highLat := absLat + dLat
	s := math.Sin(highLat)
	parallel := wgs84A / math.Sqrt(1-wgs84E2*s*s) * math.Cos(highLat)
	dLon := d / parallel

	return [4]int64{
		scaleE7(n.Lon, -dLon*deg, false),
		scaleE7(n.Lat, -dLat*deg, false),
		scaleE7(n.Lon, dLon*deg, true),
		scaleE7(n.Lat, dLat*deg, true),
	}
}

// scaleE7 computes (v+delta)*1e7 exactly and rounds it down, or up when ceil is set.
func scaleE7(v, delta float64, ceil bool) int64 {
	r := new(big.Rat).SetFloat64(v)
	r.Add(r, new(big.Rat).SetFloat64(delta))
	r.Mul(r, big.NewRat(10_000_000, 1))
	// big.Int.Div rounds toward negative infinity for a positive divisor.
	q := new(big.Int).Div(r.Num(), r.Denom())
	if ceil && !r.IsInt() {
		q.Add(q, big.NewInt(1))
	}
	return q.Int64()
}

func formatE7(v int64) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	return fmt.Sprintf("%s%d.%07d", sign, v/10_000_000, v%10_000_000)
}

func nearEcho(n *Near) *NearEcho {
	if n == nil {
		return nil
	}
	echo := &NearEcho{Near: *n, Note: "Records match by bounding-box overlap, so some may lie outside the radius. This is a screening aid, not a legal boundary check."}
	for i, v := range boundingBox(*n) {
		echo.BBoxCRS84[i] = float64(v) / 1e7
	}
	return echo
}
