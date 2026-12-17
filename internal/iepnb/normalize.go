package iepnb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// Spain WGS84 coordinate bounds covering Mainland Spain, Balearic Islands, Canary Islands, Ceuta, and Melilla.
	SpainMinLat = 26.0
	SpainMaxLat = 45.0
	SpainMinLon = -20.0
	SpainMaxLon = 6.0

	earthMeanRadiusKM        = 6371.0088
	metersPerDegreeLat       = earthMeanRadiusKM * 1000.0 * math.Pi / 180.0
	maxJSONDepth             = 64
	maxJSONTokens            = 1_500_000
	maxFeaturesPerCollection = 10_000
	maxDecimalTokenLen       = 128
	maxDecimalAbsExponent    = 300
	maxCountTokenLen         = 32
	maxCQLTextRunes          = 100
	minSiteCodeLen           = 2
	maxSiteCodeLen           = 32

	DefaultCheckToleranceM = 10
	MinCheckToleranceM     = 1
	MaxCheckToleranceM     = 5000
	DefaultCheckLimit      = 20
	MaxCheckLimit          = 100
	DefaultSearchLimit     = 20
	MaxSearchLimit         = 200
	siteLookupLimit        = 20

	protectedDisclaimerText = "Informational screening only: GeoServer WFS bbox queries evaluate bounding-box / spatial-index envelope overlap within tolerance_m (which can include points outside an irregular MultiPolygon's actual boundary, or miss recent updates not yet published in the 2024 annual layers) and are NOT a legal protected-area boundary certificate. Verify official legal boundaries on the MITECO IEPNB viewer or with the competent environmental authority."
	layersMetadataNote      = "Read-only subset of 2 verified MITECO IEPNB GeoServer WFS 2.0.0 layers (CC-BY 4.0): Red Natura 2000 (RN2000:rn2000_2024, 1,862 sites) and Espacios Naturales Protegidos (ENP:enp_2024, 1,934 protected areas). Queries request explicit non-geometry propertyName attributes via WFS JSON, excluding geometry blobs and Java array serialization fields."
)

var (
	javaArrayTokenRe  = regexp.MustCompile(`(^|[\s,;:|(])\[(?:[BCDFIJSZ]|L[A-Za-z0-9_.$]+;)@[0-9a-fA-F]{1,16}($|[\s,;:|)])`)
	siteCodeRe        = regexp.MustCompile(`^[A-Za-z0-9_-]{2,32}$`)
	validGeoGeomTypes = map[string]bool{
		"Point":              true,
		"MultiPoint":         true,
		"LineString":         true,
		"MultiLineString":    true,
		"Polygon":            true,
		"MultiPolygon":       true,
		"GeometryCollection": true,
	}

	// ValidRN2000Types lists canonical and alias inputs accepted for RN2000 designation type filtering.
	ValidRN2000Types = []string{"A", "B", "C", "zepa", "lic", "zec", "both"}
	// ValidScopes lists canonical and alias inputs accepted for terrestrial/marine scope filtering.
	ValidScopes = []string{"terrestre", "marino", "mixto", "terrestrial", "marine", "mixed"}
	// ValidDatasets lists accepted dataset selectors for exact site code lookup.
	ValidDatasets = []string{"all", "rn2000", "enp"}
)

var sourceIEPNB = SourceInfo{
	Name:    "Ministerio para la Transicion Ecologica y el Reto Demografico (MITECO) — Banco de Datos de la Naturaleza (IEPNB)",
	Service: "GeoServer WFS 2.0.0 (OGC)",
	URL:     DefaultBaseURL,
	License: "CC-BY 4.0",
}

func boolPtr(v bool) *bool { return &v }

var rn2000Layer = LayerInfo{
	Key:            "rn2000",
	Dataset:        "rn2000",
	Workspace:      "RN2000",
	EndpointPath:   "/geoserver/RN2000/wfs",
	WFSLayer:       "RN2000:rn2000_2024",
	GeometryType:   "MultiPolygon",
	ReferenceCount: 1862,
	Description:    "Red Natura 2000 protected sites in Spain (2024 annual layer: ZEPA [A], LIC/ZEC [B], and combined LIC/ZEC + ZEPA [C]).",
	// Verified via DescribeFeatureType on RN2000:rn2000_2024; explicitly excludes geom, list_ids_ccaa, list_normas, list_rutas_fotos, and lista_*_filtro.
	PropertyNames: []string{
		"id", "id_espacio_proteg", "id_ref", "id_ref_es", "nombre", "ids_ccaa_filtro",
		"id_grupo", "nb_grupo", "cod_desig", "cod_ambito", "ambito", "direcc_fuente_info",
		"dado_de_baja", "anio_alta", "anio_baja", "es_oficial", "id_organismo",
		"nombre_organismo", "descripcion", "id_iucn", "nombre_categoria_iucn",
		"superficie_ha", "figura", "desc_figura", "id_figura_proteccion_pda",
		"nombre_figura_proteccion_pda", "es_rn2000", "epsg_origen",
	},
}

var enpLayer = LayerInfo{
	Key:            "enp",
	Dataset:        "enp",
	Workspace:      "ENP",
	EndpointPath:   "/geoserver/ENP/wfs",
	WFSLayer:       "ENP:enp_2024",
	GeometryType:   "MultiPolygon",
	ReferenceCount: 1934,
	Description:    "Espacios Naturales Protegidos (ENP) in Spain (2024 annual layer: National Parks, Natural Parks, Reserves, Monuments, Protected Landscapes, and regional figures).",
	// Verified via DescribeFeatureType on ENP:enp_2024; explicitly excludes geom, list_ids_ccaa, list_normas, and list_rutas_fotos.
	PropertyNames: []string{
		"id", "id_espacio_proteg", "id_ref", "id_ref_es", "nombre", "nombre_organismo",
		"ids_ccaa_filtro", "id_grupo", "nb_grupo", "id_subgrupo", "cod_desig", "cod_ambito",
		"ambito", "direcc_fuente_info", "cod_inspire", "dado_de_baja", "anio_alta",
		"anio_baja", "es_oficial", "id_organismo", "descripcion", "id_iucn",
		"nombre_categoria_iucn", "superficie_ha", "id_figura_proteccion_pda",
		"nombre_figura_proteccion_pda", "figura", "es_enp", "epsg_origen",
	},
}

func cloneLayerInfo(l LayerInfo) LayerInfo {
	cp := l
	if len(l.PropertyNames) > 0 {
		cp.PropertyNames = append([]string(nil), l.PropertyNames...)
	}
	return cp
}

// SupportedLayers returns a copy of both verified MITECO IEPNB GeoServer WFS 2.0.0 layer definitions.
func SupportedLayers() []LayerInfo {
	return []LayerInfo{
		cloneLayerInfo(rn2000Layer),
		cloneLayerInfo(enpLayer),
	}
}

// NormalizeRN2000Type maps a caller-supplied RN2000 designation filter to its canonical upstream figura code ('A', 'B', or 'C').
func NormalizeRN2000Type(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Message: "type contains invalid UTF-8"}
	}
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "a", "zepa":
		return "A", nil
	case "b", "lic", "zec", "lic_zec", "lic/zec":
		return "B", nil
	case "c", "both", "lic_zec_zepa", "lic/zec + zepa":
		return "C", nil
	default:
		return "", &ValidationError{Message: fmt.Sprintf("invalid RN2000 type %q: expected one of A (ZEPA), B (LIC/ZEC), C (LIC/ZEC + ZEPA), zepa, lic, zec, or both", strings.TrimSpace(raw))}
	}
}

// NormalizeScope maps a caller-supplied terrestrial/marine scope filter to its exact upstream ambito value.
func NormalizeScope(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Message: "scope contains invalid UTF-8"}
	}
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "terrestre", "terrestrial", "t":
		return "Terrestre", nil
	case "marino", "marine", "m":
		return "Marino", nil
	case "mixto", "mixed", "marino_y_terrestre", "marino y terrestre", "mt":
		return "Marino y Terrestre", nil
	default:
		return "", &ValidationError{Message: fmt.Sprintf("invalid scope %q: expected one of terrestre, marino, mixto, terrestrial, marine, or mixed", strings.TrimSpace(raw))}
	}
}

// NormalizeDataset validates the dataset selector for site code lookup ("all", "rn2000", or "enp").
func NormalizeDataset(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Message: "dataset contains invalid UTF-8"}
	}
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return "all", nil
	}
	switch norm {
	case "all", "rn2000", "enp":
		return norm, nil
	default:
		return "", &ValidationError{Message: fmt.Sprintf("invalid dataset %q: expected one of all, rn2000, or enp", strings.TrimSpace(raw))}
	}
}

// NormalizeSiteCode strictly validates an exact site lookup code (e.g. ES0000024, ES702001, 389013) pre-I/O.
func NormalizeSiteCode(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Message: "site code contains invalid UTF-8"}
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < minSiteCodeLen || len(trimmed) > maxSiteCodeLen || !siteCodeRe.MatchString(trimmed) {
		return "", &ValidationError{Message: fmt.Sprintf("invalid site code %q: must be %d-%d ASCII alphanumeric, '-' or '_' characters (e.g. ES0000024 or ES702001)", trimmed, minSiteCodeLen, maxSiteCodeLen)}
	}
	return strings.ToUpper(trimmed), nil
}

// ValidateCQLSearchText strictly validates a user-supplied CQL ILIKE text term pre-I/O:
// rejects empty/whitespace, invalid UTF-8, wildcard characters (%, _, *), SQL/CQL delimiters and comments,
// control/BiDi characters, and punctuation-only (empty-folding) terms lacking any letter or digit.
func ValidateCQLSearchText(raw, fieldName string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Message: fmt.Sprintf("%s contains invalid UTF-8", fieldName)}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", &ValidationError{Message: fmt.Sprintf("%s must not be empty", fieldName)}
	}
	if strings.Contains(trimmed, "--") || strings.Contains(trimmed, "/*") || strings.Contains(trimmed, "*/") {
		return "", &ValidationError{Message: fmt.Sprintf("%s contains forbidden CQL comment sequence", fieldName)}
	}
	runeCount := 0
	hasAlphaNum := false
	for _, r := range trimmed {
		runeCount++
		if runeCount > maxCQLTextRunes {
			return "", &ValidationError{Message: fmt.Sprintf("%s must not exceed %d characters", fieldName, maxCQLTextRunes)}
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBiDiOrLineSep(r) {
			return "", &ValidationError{Message: fmt.Sprintf("%s contains forbidden control or bidirectional characters", fieldName)}
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlphaNum = true
			continue
		}
		switch r {
		case ' ', '-', '\'', '`', '.', '/', ',', '·', '+', '&', '(', ')':
			// Reject parentheses to prevent CQL expression grouping injection.
			if r == '(' || r == ')' {
				return "", &ValidationError{Message: fmt.Sprintf("%s contains forbidden CQL character %q", fieldName, r)}
			}
			continue
		default:
			return "", &ValidationError{Message: fmt.Sprintf("%s contains forbidden character %q (wildcards and CQL operators are not allowed)", fieldName, r)}
		}
	}
	if !hasAlphaNum {
		return "", &ValidationError{Message: fmt.Sprintf("%s must contain at least one letter or digit", fieldName)}
	}
	return collapseSpaces(trimmed), nil
}

func isBiDiOrLineSep(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x2028 || r == 0x2029
}

// escapeCQLString escapes single quotes for CQL string literals.
func escapeCQLString(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// ParseExactSpainCoords validates decimal latitude and longitude tokens against exact WGS84 and
// Spain bounds (lat [26, 45], lon [-20, 6]) BEFORE converting to float64, preventing binary64
// boundary rounding from accepting out-of-range literals.
func ParseExactSpainCoords(rawLat, rawLon string) (float64, float64, error) {
	latRat, err := parseBoundedDecimalRat(rawLat)
	if err != nil {
		return 0, 0, &ValidationError{Message: fmt.Sprintf("invalid latitude: %v", err)}
	}
	lonRat, err := parseBoundedDecimalRat(rawLon)
	if err != nil {
		return 0, 0, &ValidationError{Message: fmt.Sprintf("invalid longitude: %v", err)}
	}

	minWGS84Lat := big.NewRat(-90, 1)
	maxWGS84Lat := big.NewRat(90, 1)
	if latRat.Cmp(minWGS84Lat) < 0 || latRat.Cmp(maxWGS84Lat) > 0 {
		return 0, 0, &ValidationError{Message: fmt.Sprintf("latitude %s is outside valid WGS84 range [-90, 90]", rawLat)}
	}
	minWGS84Lon := big.NewRat(-180, 1)
	maxWGS84Lon := big.NewRat(180, 1)
	if lonRat.Cmp(minWGS84Lon) < 0 || lonRat.Cmp(maxWGS84Lon) > 0 {
		return 0, 0, &ValidationError{Message: fmt.Sprintf("longitude %s is outside valid WGS84 range [-180, 180]", rawLon)}
	}

	minSpainLat := big.NewRat(int64(SpainMinLat), 1)
	maxSpainLat := big.NewRat(int64(SpainMaxLat), 1)
	minSpainLon := big.NewRat(int64(SpainMinLon), 1)
	maxSpainLon := big.NewRat(int64(SpainMaxLon), 1)

	inSpain := latRat.Cmp(minSpainLat) >= 0 && latRat.Cmp(maxSpainLat) <= 0 &&
		lonRat.Cmp(minSpainLon) >= 0 && lonRat.Cmp(maxSpainLon) <= 0
	if !inSpain {
		swappedInSpain := lonRat.Cmp(minSpainLat) >= 0 && lonRat.Cmp(maxSpainLat) <= 0 &&
			latRat.Cmp(minSpainLon) >= 0 && latRat.Cmp(maxSpainLon) <= 0
		if swappedInSpain {
			return 0, 0, &ValidationError{
				Message: fmt.Sprintf(
					"coordinates (lat=%s, lon=%s) are outside Spain bounds (lat [26, 45], lon [-20, 6]); they appear to be swapped — did you mean --lat %s --lon %s?",
					rawLat, rawLon, rawLon, rawLat,
				),
			}
		}
		return 0, 0, &ValidationError{
			Message: fmt.Sprintf(
				"coordinates (lat=%s, lon=%s) are outside Spain bounds (lat [26, 45], lon [-20, 6])",
				rawLat, rawLon,
			),
		}
	}

	latF, err := ratToFiniteFloat64(latRat)
	if err != nil {
		return 0, 0, &ValidationError{Message: fmt.Sprintf("invalid latitude: %v", err)}
	}
	lonF, err := ratToFiniteFloat64(lonRat)
	if err != nil {
		return 0, 0, &ValidationError{Message: fmt.Sprintf("invalid longitude: %v", err)}
	}
	return latF, lonF, nil
}

func ratToFiniteFloat64(rat *big.Rat) (float64, error) {
	f, _ := rat.Float64()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, errors.New("non-finite number")
	}
	if rat.Sign() != 0 && f == 0 {
		return 0, errors.New("nonzero decimal underflowed float64")
	}
	return f, nil
}

// ValidateSpainCoords validates WGS84 coordinates against Spain bounds (lat [26, 45], lon [-20, 6])
// and detects swapped latitude/longitude arguments with an actionable hint.
func ValidateSpainCoords(lat, lon float64) error {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		return &ValidationError{Message: fmt.Sprintf("latitude %v is outside valid WGS84 range [-90, 90]", lat)}
	}
	if math.IsNaN(lon) || math.IsInf(lon, 0) || lon < -180 || lon > 180 {
		return &ValidationError{Message: fmt.Sprintf("longitude %v is outside valid WGS84 range [-180, 180]", lon)}
	}
	inSpain := lat >= SpainMinLat && lat <= SpainMaxLat && lon >= SpainMinLon && lon <= SpainMaxLon
	if !inSpain {
		swappedInSpain := lon >= SpainMinLat && lon <= SpainMaxLat && lat >= SpainMinLon && lat <= SpainMaxLon
		if swappedInSpain {
			return &ValidationError{
				Message: fmt.Sprintf(
					"coordinates (lat=%s, lon=%s) are outside Spain bounds (lat [26, 45], lon [-20, 6]); they appear to be swapped — did you mean --lat %s --lon %s?",
					strconv.FormatFloat(lat, 'f', -1, 64),
					strconv.FormatFloat(lon, 'f', -1, 64),
					strconv.FormatFloat(lon, 'f', -1, 64),
					strconv.FormatFloat(lat, 'f', -1, 64),
				),
			}
		}
		return &ValidationError{
			Message: fmt.Sprintf(
				"coordinates (lat=%s, lon=%s) are outside Spain bounds (lat [26, 45], lon [-20, 6])",
				strconv.FormatFloat(lat, 'f', -1, 64),
				strconv.FormatFloat(lon, 'f', -1, 64),
			),
		}
	}
	return nil
}

// ValidateCheckPointOptions validates inputs for concurrent RN2000 + ENP point screening pre-I/O.
func ValidateCheckPointOptions(opts CheckPointOptions) error {
	if err := ValidateSpainCoords(opts.Lat, opts.Lon); err != nil {
		return err
	}
	if opts.ToleranceM < MinCheckToleranceM || opts.ToleranceM > MaxCheckToleranceM {
		return &ValidationError{Message: fmt.Sprintf("tolerance_m must be between %d and %d meters", MinCheckToleranceM, MaxCheckToleranceM)}
	}
	if opts.Limit < 1 || opts.Limit > MaxCheckLimit {
		return &ValidationError{Message: fmt.Sprintf("limit must be between 1 and %d", MaxCheckLimit)}
	}
	return nil
}

// ValidateSearchRN2000Options validates and canonicalizes RN2000 search options pre-I/O.
func ValidateSearchRN2000Options(opts SearchRN2000Options) (SearchRN2000Options, error) {
	out := opts
	if out.Limit == 0 {
		out.Limit = DefaultSearchLimit
	}
	if out.Limit < 1 || out.Limit > MaxSearchLimit {
		return SearchRN2000Options{}, &ValidationError{Message: fmt.Sprintf("limit must be between 1 and %d", MaxSearchLimit)}
	}
	if out.Query != "" {
		q, err := ValidateCQLSearchText(out.Query, "query")
		if err != nil {
			return SearchRN2000Options{}, err
		}
		out.Query = q
	}
	if out.Type != "" {
		t, err := NormalizeRN2000Type(out.Type)
		if err != nil {
			return SearchRN2000Options{}, err
		}
		out.Type = t
	}
	if out.Scope != "" {
		s, err := NormalizeScope(out.Scope)
		if err != nil {
			return SearchRN2000Options{}, err
		}
		out.Scope = s
	}
	return out, nil
}

// ValidateSearchENPOptions validates and canonicalizes ENP search options pre-I/O.
func ValidateSearchENPOptions(opts SearchENPOptions) (SearchENPOptions, error) {
	out := opts
	if out.Limit == 0 {
		out.Limit = DefaultSearchLimit
	}
	if out.Limit < 1 || out.Limit > MaxSearchLimit {
		return SearchENPOptions{}, &ValidationError{Message: fmt.Sprintf("limit must be between 1 and %d", MaxSearchLimit)}
	}
	if out.Query != "" {
		q, err := ValidateCQLSearchText(out.Query, "query")
		if err != nil {
			return SearchENPOptions{}, err
		}
		out.Query = q
	}
	if out.Designation != "" {
		d, err := ValidateCQLSearchText(out.Designation, "designation")
		if err != nil {
			return SearchENPOptions{}, err
		}
		out.Designation = d
	}
	if out.Scope != "" {
		s, err := NormalizeScope(out.Scope)
		if err != nil {
			return SearchENPOptions{}, err
		}
		out.Scope = s
	}
	return out, nil
}

// ValidateSiteLookupOptions validates and canonicalizes exact site lookup options pre-I/O.
func ValidateSiteLookupOptions(opts SiteLookupOptions) (SiteLookupOptions, error) {
	code, err := NormalizeSiteCode(opts.Code)
	if err != nil {
		return SiteLookupOptions{}, err
	}
	ds, err := NormalizeDataset(opts.Dataset)
	if err != nil {
		return SiteLookupOptions{}, err
	}
	return SiteLookupOptions{Code: code, Dataset: ds}, nil
}

// ComputeWGS84BBox computes a spherical WGS84 bounding box [minLon, minLat, maxLon, maxLat] around (lat, lon)
// with half-width distanceMeters along latitude and longitude, rounding limits outward to 7 decimal degrees
// (~1.1 cm resolution) so small tolerances never collapse to a point or shrink below the requested width.
func ComputeWGS84BBox(lat, lon, distanceMeters float64) [4]float64 {
	dLat := distanceMeters / metersPerDegreeLat
	cosLat := math.Cos(lat * math.Pi / 180.0)
	if cosLat < 0.01 {
		cosLat = 0.01
	}
	dLon := distanceMeters / (metersPerDegreeLat * cosLat)

	minLon := math.Max(-180.0, floorCoord7(lon-dLon))
	maxLon := math.Min(180.0, ceilCoord7(lon+dLon))
	minLat := math.Max(-90.0, floorCoord7(lat-dLat))
	maxLat := math.Min(90.0, ceilCoord7(lat+dLat))
	return [4]float64{minLon, minLat, maxLon, maxLat}
}

// FormatBBoxCRS84 encodes [minLon, minLat, maxLon, maxLat] as an unambiguous OGC WFS 2.0.0 CRS:84 bbox.
func FormatBBoxCRS84(bbox [4]float64) string {
	return fmt.Sprintf("%.7f,%.7f,%.7f,%.7f,CRS:84", bbox[0], bbox[1], bbox[2], bbox[3])
}

func floorCoord7(v float64) float64 {
	return math.Floor(v*1e7) / 1e7
}

func ceilCoord7(v float64) float64 {
	return math.Ceil(v*1e7) / 1e7
}

// scrubWFSString removes leading/trailing whitespace, literal "null" sentinels, and both whole-value
// and narrowly bounded embedded Java array-identity artifacts (e.g. "[Ljava.lang.Integer;@599c6460").
func scrubWFSString(s string) string {
	t := strings.TrimSpace(s)
	if t == "" || strings.EqualFold(t, "null") {
		return ""
	}
	if strings.HasPrefix(t, "[B@") || strings.HasPrefix(t, "[C@") || (strings.HasPrefix(t, "[L") && strings.Contains(t, "@")) {
		if !strings.ContainsAny(t, " \t\r\n") {
			return ""
		}
	}
	for {
		replaced := javaArrayTokenRe.ReplaceAllString(t, "$1$2")
		if replaced == t {
			break
		}
		t = replaced
	}
	t = strings.TrimSpace(collapseSpaces(t))
	if t == "" || strings.EqualFold(t, "null") {
		return ""
	}
	return t
}

func collapseSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			if prevSpace {
				continue
			}
			prevSpace = true
			b.WriteByte(' ')
			continue
		}
		prevSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

type propKind uint8

const (
	propNull propKind = iota
	propString
	propNumber
	propBool
	propOther
)

type rawProp struct {
	kind propKind
	str  string
	num  string
	bval bool
}

type rawFeature struct {
	ID         string
	Properties map[string]rawProp
}

type parsedCollection struct {
	NumberMatched       *int
	NumberReturned      *int
	TotalFeatures       *int
	HasTotalFeaturesKey bool
	HasNextLink         bool
	WireCount           int
	Features            []rawFeature
}

type tokenBudget struct {
	ctx   context.Context
	count int
}

func (tb *tokenBudget) next(dec *json.Decoder) (json.Token, error) {
	tb.count++
	if tb.count > maxJSONTokens {
		return nil, errors.New("JSON token budget exceeded")
	}
	if tb.count&0x1ff == 0 && tb.ctx != nil {
		if err := tb.ctx.Err(); err != nil {
			return nil, err
		}
	}
	return dec.Token()
}

// parseFeatureCollectionStrict parses and validates a GeoJSON FeatureCollection in a single streaming pass:
// rejects duplicate keys (including escaped equivalents) at every nesting depth, enforces depth/token/feature
// caps, validates Feature structure (type:"Feature", properties object/null, geometry null/valid GeoJSON object),
// retains at most maxRetain features in memory, and reconciles declared counts against wire counts before clipping.
func parseFeatureCollectionStrict(ctx context.Context, raw []byte, label string, maxRetain int) (*parsedCollection, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tb := &tokenBudget{ctx: ctx}

	tok, err := tb.next(dec)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s returned malformed JSON", label)}
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s did not return a JSON object", label)}
	}

	seenTop := make(map[string]struct{}, 8)
	var (
		colType             string
		sawType             bool
		sawFeatures         bool
		matchedPtr          *int
		returnedPtr         *int
		totalFeaturesPtr    *int
		hasTotalFeaturesKey bool
		hasNextLink         bool
		wireCount           int
		features            []rawFeature
	)

	for dec.More() {
		keyTok, err := tb.next(dec)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s returned malformed JSON object", label)}
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s returned malformed JSON key", label)}
		}
		if _, dup := seenTop[key]; dup {
			return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s returned ambiguous duplicate JSON member", label)}
		}
		seenTop[key] = struct{}{}

		switch key {
		case "type":
			valTok, err := tb.next(dec)
			if err != nil {
				return nil, mapStreamParseErr(ctx, err, label, "malformed type field")
			}
			s, ok := valTok.(string)
			if !ok {
				return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s did not return a GeoJSON FeatureCollection", label)}
			}
			colType = s
			sawType = true

		case "numberMatched":
			v, err := readStreamWFSCount(tb, dec, "numberMatched")
			if err != nil {
				return nil, mapStreamParseErr(ctx, err, label, "invalid numberMatched")
			}
			matchedPtr = v

		case "numberReturned":
			v, err := readStreamWFSCount(tb, dec, "numberReturned")
			if err != nil {
				return nil, mapStreamParseErr(ctx, err, label, "invalid numberReturned")
			}
			returnedPtr = v

		case "totalFeatures":
			hasTotalFeaturesKey = true
			v, err := readStreamWFSCount(tb, dec, "totalFeatures")
			if err != nil {
				return nil, mapStreamParseErr(ctx, err, label, "invalid totalFeatures")
			}
			totalFeaturesPtr = v

		case "links":
			nextFound, err := readStreamLinks(tb, dec, 1)
			if err != nil {
				return nil, mapStreamParseErr(ctx, err, label, "malformed links field")
			}
			hasNextLink = nextFound

		case "features":
			sawFeatures = true
			feats, wc, err := readStreamFeaturesArray(tb, dec, label, maxRetain)
			if err != nil {
				if ctx != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				var upErr *UpstreamError
				if errors.As(err, &upErr) {
					return nil, upErr
				}
				return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s contained malformed features array: %v", label, err)}
			}
			features = feats
			wireCount = wc

		default:
			if err := skipAndValidateStreamValue(tb, dec, 1); err != nil {
				return nil, mapStreamParseErr(ctx, err, label, "malformed JSON member")
			}
		}
	}

	endTok, err := tb.next(dec)
	if err != nil {
		return nil, mapStreamParseErr(ctx, err, label, "unterminated JSON object")
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s returned malformed JSON object", label)}
	}
	if _, err := tb.next(dec); !errors.Is(err, io.EOF) {
		return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s returned trailing JSON content", label)}
	}

	if !sawType || colType != "FeatureCollection" {
		return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s did not return a GeoJSON FeatureCollection", label)}
	}
	if !sawFeatures {
		return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s FeatureCollection is missing features array", label)}
	}

	// Reconcile declared WFS counts against actual wire features BEFORE local clipping.
	if returnedPtr != nil && *returnedPtr != wireCount {
		return nil, &UpstreamError{
			Message: fmt.Sprintf("IEPNB WFS %s returned contradictory counts: numberReturned=%d does not match wire feature count %d", label, *returnedPtr, wireCount),
		}
	}
	if matchedPtr != nil && *matchedPtr < wireCount {
		return nil, &UpstreamError{
			Message: fmt.Sprintf("IEPNB WFS %s returned contradictory counts: numberMatched=%d is less than wire feature count %d", label, *matchedPtr, wireCount),
		}
	}
	if matchedPtr != nil && returnedPtr != nil && *matchedPtr < *returnedPtr {
		return nil, &UpstreamError{
			Message: fmt.Sprintf("IEPNB WFS %s returned contradictory counts: numberMatched=%d is less than numberReturned=%d", label, *matchedPtr, *returnedPtr),
		}
	}

	if features == nil {
		features = []rawFeature{}
	}

	return &parsedCollection{
		NumberMatched:       matchedPtr,
		NumberReturned:      returnedPtr,
		TotalFeatures:       totalFeaturesPtr,
		HasTotalFeaturesKey: hasTotalFeaturesKey,
		HasNextLink:         hasNextLink,
		WireCount:           wireCount,
		Features:            features,
	}, nil
}

func mapStreamParseErr(ctx context.Context, err error, label, detail string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var upErr *UpstreamError
	if errors.As(err, &upErr) {
		return upErr
	}
	return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s had %s: %v", label, detail, err)}
}

func readStreamWFSCount(tb *tokenBudget, dec *json.Decoder, fieldName string) (*int, error) {
	tok, err := tb.next(dec)
	if err != nil {
		return nil, errors.New("malformed count value")
	}
	switch v := tok.(type) {
	case nil:
		return nil, nil
	case string:
		if len(v) > maxCountTokenLen {
			return nil, fmt.Errorf("%s must be a non-negative integer or \"unknown\"", fieldName)
		}
		s := strings.TrimSpace(v)
		if strings.EqualFold(s, "unknown") || s == "" {
			return nil, nil
		}
		if !isAllASCIIUnsignedDigits(s) {
			return nil, fmt.Errorf("%s must be a non-negative integer or \"unknown\"", fieldName)
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%s out of range", fieldName)
		}
		return &n, nil
	case json.Number:
		n, err := ParseExactJSONInt64([]byte(v))
		if err != nil || n < 0 || n > math.MaxInt {
			return nil, fmt.Errorf("%s must be a non-negative integer", fieldName)
		}
		iv := int(n)
		return &iv, nil
	default:
		return nil, fmt.Errorf("%s must be a non-negative integer or \"unknown\"", fieldName)
	}
}

func readStreamLinks(tb *tokenBudget, dec *json.Decoder, depth int) (bool, error) {
	if depth > maxJSONDepth {
		return false, errors.New("JSON nesting depth exceeded")
	}
	tok, err := tb.next(dec)
	if err != nil {
		return false, err
	}
	if tok == nil {
		return false, nil
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '[' {
		return false, errors.New("links must be an array or null")
	}
	hasNext := false
	for dec.More() {
		itemTok, err := tb.next(dec)
		if err != nil {
			return false, err
		}
		if id, ok := itemTok.(json.Delim); ok && id == '{' {
			seen := make(map[string]struct{}, 4)
			for dec.More() {
				kt, err := tb.next(dec)
				if err != nil {
					return false, err
				}
				k, ok := kt.(string)
				if !ok {
					return false, errors.New("expected string key")
				}
				if _, dup := seen[k]; dup {
					return false, errors.New("duplicate JSON key in links")
				}
				seen[k] = struct{}{}
				if k == "rel" {
					vt, err := tb.next(dec)
					if err != nil {
						return false, err
					}
					if rs, ok := vt.(string); ok && strings.EqualFold(strings.TrimSpace(rs), "next") {
						hasNext = true
					} else if vd, ok := vt.(json.Delim); ok {
						if err := skipDelimited(tb, dec, vd, depth+2); err != nil {
							return false, err
						}
					}
				} else {
					if err := skipAndValidateStreamValue(tb, dec, depth+2); err != nil {
						return false, err
					}
				}
			}
			endT, err := tb.next(dec)
			if err != nil {
				return false, err
			}
			if ed, ok := endT.(json.Delim); !ok || ed != '}' {
				return false, errors.New("unterminated link object")
			}
		} else if id, ok := itemTok.(json.Delim); ok {
			if err := skipDelimited(tb, dec, id, depth+1); err != nil {
				return false, err
			}
		}
	}
	endT, err := tb.next(dec)
	if err != nil {
		return false, err
	}
	if ed, ok := endT.(json.Delim); !ok || ed != ']' {
		return false, errors.New("unterminated links array")
	}
	return hasNext, nil
}

func readStreamFeaturesArray(tb *tokenBudget, dec *json.Decoder, label string, maxRetain int) ([]rawFeature, int, error) {
	tok, err := tb.next(dec)
	if err != nil {
		return nil, 0, err
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '[' {
		return nil, 0, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s features field must be an array", label)}
	}
	capHint := maxRetain
	if capHint <= 0 || capHint > 64 {
		capHint = 16
	}
	retained := make([]rawFeature, 0, capHint)
	wireCount := 0
	for dec.More() {
		if wireCount >= maxFeaturesPerCollection {
			return nil, 0, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s exceeded maximum feature budget (%d)", label, maxFeaturesPerCollection)}
		}
		retain := maxRetain <= 0 || len(retained) < maxRetain
		rf, err := readStreamFeature(tb, dec, label, wireCount, retain)
		if err != nil {
			return nil, 0, err
		}
		if retain {
			retained = append(retained, rf)
		}
		wireCount++
	}
	endT, err := tb.next(dec)
	if err != nil {
		return nil, 0, err
	}
	if ed, ok := endT.(json.Delim); !ok || ed != ']' {
		return nil, 0, errors.New("unterminated features array")
	}
	return retained, wireCount, nil
}

func readStreamFeature(tb *tokenBudget, dec *json.Decoder, label string, idx int, retain bool) (rawFeature, error) {
	tok, err := tb.next(dec)
	if err != nil {
		return rawFeature{}, err
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] must be a non-null GeoJSON Feature object", label, idx)}
	}
	seen := make(map[string]struct{}, 6)
	var (
		fid           string
		sawFeatureTyp bool
		sawProps      bool
		props         map[string]rawProp
	)

	for dec.More() {
		kt, err := tb.next(dec)
		if err != nil {
			return rawFeature{}, err
		}
		key, ok := kt.(string)
		if !ok {
			return rawFeature{}, errors.New("expected string key in feature")
		}
		if _, dup := seen[key]; dup {
			return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] contained duplicate JSON member", label, idx)}
		}
		seen[key] = struct{}{}

		switch key {
		case "type":
			vt, err := tb.next(dec)
			if err != nil {
				return rawFeature{}, err
			}
			ts, ok := vt.(string)
			if !ok || ts != "Feature" {
				return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] must have type \"Feature\"", label, idx)}
			}
			sawFeatureTyp = true

		case "id":
			vt, err := tb.next(dec)
			if err != nil {
				return rawFeature{}, err
			}
			switch idv := vt.(type) {
			case nil:
			case string:
				if retain {
					fid = scrubWFSString(idv)
				}
			case json.Number:
				if _, err := ParseExactJSONFloat64([]byte(idv)); err != nil {
					return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] has invalid numeric id", label, idx)}
				}
				if retain {
					fid = string(idv)
				}
			default:
				return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] has invalid id type", label, idx)}
			}

		case "geometry":
			if err := validateStreamGeometry(tb, dec, label, idx, 3); err != nil {
				return rawFeature{}, err
			}

		case "properties":
			sawProps = true
			p, err := readStreamProperties(tb, dec, label, idx, 3, retain)
			if err != nil {
				return rawFeature{}, err
			}
			props = p

		default:
			if err := skipAndValidateStreamValue(tb, dec, 3); err != nil {
				return rawFeature{}, err
			}
		}
	}

	endT, err := tb.next(dec)
	if err != nil {
		return rawFeature{}, err
	}
	if ed, ok := endT.(json.Delim); !ok || ed != '}' {
		return rawFeature{}, errors.New("unterminated feature object")
	}
	if !sawFeatureTyp {
		return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] is missing type \"Feature\"", label, idx)}
	}
	if !sawProps {
		return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] is missing properties member", label, idx)}
	}
	if retain && props == nil {
		props = map[string]rawProp{}
	}
	return rawFeature{ID: fid, Properties: props}, nil
}

func validateStreamGeometry(tb *tokenBudget, dec *json.Decoder, label string, idx, depth int) error {
	if depth > maxJSONDepth {
		return errors.New("JSON nesting depth exceeded")
	}
	tok, err := tb.next(dec)
	if err != nil {
		return err
	}
	if tok == nil {
		return nil // null geometry is normal for WFS non-geometry propertyName projections
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry must be null or a GeoJSON object", label, idx)}
	}
	seen := make(map[string]struct{}, 4)
	validType := false
	for dec.More() {
		kt, err := tb.next(dec)
		if err != nil {
			return err
		}
		k, ok := kt.(string)
		if !ok {
			return errors.New("expected string key in geometry")
		}
		if _, dup := seen[k]; dup {
			return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry contained duplicate JSON member", label, idx)}
		}
		seen[k] = struct{}{}
		if k == "type" {
			vt, err := tb.next(dec)
			if err != nil {
				return err
			}
			ts, ok := vt.(string)
			if !ok || !validGeoGeomTypes[ts] {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry has invalid GeoJSON type", label, idx)}
			}
			validType = true
		} else {
			if err := skipAndValidateStreamValue(tb, dec, depth+1); err != nil {
				return err
			}
		}
	}
	endT, err := tb.next(dec)
	if err != nil {
		return err
	}
	if ed, ok := endT.(json.Delim); !ok || ed != '}' {
		return errors.New("unterminated geometry object")
	}
	if !validType {
		return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry is missing a valid GeoJSON type", label, idx)}
	}
	return nil
}

func readStreamProperties(tb *tokenBudget, dec *json.Decoder, label string, idx, depth int, retain bool) (map[string]rawProp, error) {
	if depth > maxJSONDepth {
		return nil, errors.New("JSON nesting depth exceeded")
	}
	tok, err := tb.next(dec)
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].properties must be an object or null", label, idx)}
	}
	seen := make(map[string]struct{}, 16)
	var props map[string]rawProp
	if retain {
		props = make(map[string]rawProp, 16)
	}
	for dec.More() {
		kt, err := tb.next(dec)
		if err != nil {
			return nil, err
		}
		k, ok := kt.(string)
		if !ok {
			return nil, errors.New("expected string key in properties")
		}
		if _, dup := seen[k]; dup {
			return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].properties contained duplicate JSON member", label, idx)}
		}
		seen[k] = struct{}{}

		vt, err := tb.next(dec)
		if err != nil {
			return nil, err
		}
		switch val := vt.(type) {
		case nil:
			if retain {
				props[k] = rawProp{kind: propNull}
			}
		case string:
			if retain {
				props[k] = rawProp{kind: propString, str: val}
			}
		case json.Number:
			if retain {
				props[k] = rawProp{kind: propNumber, num: string(val)}
			}
		case bool:
			if retain {
				props[k] = rawProp{kind: propBool, bval: val}
			}
		case json.Delim:
			if err := skipDelimited(tb, dec, val, depth+1); err != nil {
				return nil, err
			}
			if retain {
				props[k] = rawProp{kind: propOther}
			}
		default:
			if retain {
				props[k] = rawProp{kind: propOther}
			}
		}
	}
	endT, err := tb.next(dec)
	if err != nil {
		return nil, err
	}
	if ed, ok := endT.(json.Delim); !ok || ed != '}' {
		return nil, errors.New("unterminated properties object")
	}
	return props, nil
}

func skipAndValidateStreamValue(tb *tokenBudget, dec *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return errors.New("JSON nesting depth exceeded")
	}
	tok, err := tb.next(dec)
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); ok {
		return skipDelimited(tb, dec, d, depth)
	}
	return nil
}

func skipDelimited(tb *tokenBudget, dec *json.Decoder, open json.Delim, depth int) error {
	if depth > maxJSONDepth {
		return errors.New("JSON nesting depth exceeded")
	}
	switch open {
	case '{':
		seen := make(map[string]struct{}, 4)
		for dec.More() {
			kt, err := tb.next(dec)
			if err != nil {
				return err
			}
			k, ok := kt.(string)
			if !ok {
				return errors.New("expected string key")
			}
			if _, dup := seen[k]; dup {
				return errors.New("duplicate JSON member")
			}
			seen[k] = struct{}{}
			if err := skipAndValidateStreamValue(tb, dec, depth+1); err != nil {
				return err
			}
		}
		endT, err := tb.next(dec)
		if err != nil {
			return err
		}
		if ed, ok := endT.(json.Delim); !ok || ed != '}' {
			return errors.New("unterminated JSON object")
		}
		return nil
	case '[':
		for dec.More() {
			if err := skipAndValidateStreamValue(tb, dec, depth+1); err != nil {
				return err
			}
		}
		endT, err := tb.next(dec)
		if err != nil {
			return err
		}
		if ed, ok := endT.(json.Delim); !ok || ed != ']' {
			return errors.New("unterminated JSON array")
		}
		return nil
	default:
		return errors.New("unexpected JSON delimiter")
	}
}

func getPropString(props map[string]rawProp, keys ...string) string {
	for _, k := range keys {
		p, ok := props[k]
		if !ok {
			continue
		}
		switch p.kind {
		case propString:
			if s := scrubWFSString(p.str); s != "" {
				return s
			}
		case propNumber:
			if _, err := ParseExactJSONFloat64([]byte(p.num)); err == nil {
				return p.num
			}
		}
	}
	return ""
}

// getPropFloat parses an optional finite number from a JSON number or strict decimal string.
// Returns (nil, false) when absent/null/empty, (ptr, false) on success, or (nil, true) when malformed.
func getPropFloat(props map[string]rawProp, keys ...string) (*float64, bool) {
	for _, k := range keys {
		p, ok := props[k]
		if !ok || p.kind == propNull {
			continue
		}
		switch p.kind {
		case propString:
			s := scrubWFSString(p.str)
			if s == "" {
				continue
			}
			f, err := ParseExactJSONFloat64([]byte(s))
			if err != nil {
				return nil, true
			}
			return &f, false
		case propNumber:
			f, err := ParseExactJSONFloat64([]byte(p.num))
			if err != nil {
				return nil, true
			}
			return &f, false
		default:
			return nil, true
		}
	}
	return nil, false
}

// getPropInt parses an optional exact integer from a JSON number or strict decimal integral string.
// Returns (nil, false) when absent/null/empty, (ptr, false) on success, or (nil, true) when malformed.
func getPropInt(props map[string]rawProp, keys ...string) (*int, bool) {
	for _, k := range keys {
		p, ok := props[k]
		if !ok || p.kind == propNull {
			continue
		}
		switch p.kind {
		case propString:
			s := scrubWFSString(p.str)
			if s == "" {
				continue
			}
			n, err := ParseExactJSONInt64([]byte(s))
			if err != nil || n < math.MinInt || n > math.MaxInt {
				return nil, true
			}
			v := int(n)
			return &v, false
		case propNumber:
			n, err := ParseExactJSONInt64([]byte(p.num))
			if err != nil || n < math.MinInt || n > math.MaxInt {
				return nil, true
			}
			v := int(n)
			return &v, false
		default:
			return nil, true
		}
	}
	return nil, false
}

// getPropBool parses an optional JSON boolean without fabricating false for absent/null/malformed values.
func getPropBool(props map[string]rawProp, key string) (*bool, bool) {
	p, ok := props[key]
	if !ok || p.kind == propNull {
		return nil, false
	}
	if p.kind == propBool {
		v := p.bval
		return &v, false
	}
	return nil, true
}

// getPropFlagBool parses an optional 0/1 integer flag (such as dado_de_baja) strictly into *bool.
func getPropFlagBool(props map[string]rawProp, key string) (*bool, bool) {
	n, bad := getPropInt(props, key)
	if bad {
		return nil, true
	}
	if n == nil {
		return nil, false
	}
	switch *n {
	case 0:
		return boolPtr(false), false
	case 1:
		return boolPtr(true), false
	default:
		return nil, true
	}
}

func normalizeSiteFeatures(layer LayerInfo, raw []rawFeature) ([]SiteRecord, []string) {
	out := make([]SiteRecord, 0, len(raw))
	badOptional := 0
	for _, rf := range raw {
		p := rf.Properties
		recordID, b1 := getPropInt(p, "id")
		groupID, b2 := getPropInt(p, "id_grupo")
		subgroupID, b3 := getPropInt(p, "id_subgrupo")
		iucnID, b4 := getPropInt(p, "id_iucn")
		designatedYear, b5 := getPropInt(p, "anio_alta")
		decommissioned, b6 := getPropFlagBool(p, "dado_de_baja")
		areaHA, b7 := getPropFloat(p, "superficie_ha")
		sourceEPSG, b8 := getPropInt(p, "epsg_origen")
		isRN2000, b9 := getPropBool(p, "es_rn2000")
		isENP, b10 := getPropBool(p, "es_enp")
		if b1 || b2 || b3 || b4 || b5 || b6 || b7 || b8 || b9 || b10 {
			badOptional++
		}

		idRef := getPropString(p, "id_ref")
		idRefES := getPropString(p, "id_ref_es")

		var siteCode, designationCode, designation string
		if layer.Dataset == "rn2000" {
			siteCode = idRef
			if siteCode == "" {
				siteCode = idRefES
			}
			designationCode = getPropString(p, "figura")
			designation = getPropString(p, "desc_figura")
			if designation == "" {
				designation = designationCode
			}
		} else {
			siteCode = idRefES
			if siteCode == "" {
				siteCode = idRef
			}
			designationCode = getPropString(p, "cod_desig")
			designation = getPropString(p, "figura")
		}

		out = append(out, SiteRecord{
			Dataset:            layer.Dataset,
			WFSLayer:           layer.WFSLayer,
			FeatureID:          rf.ID,
			RecordID:           recordID,
			SiteCode:           siteCode,
			IDRef:              idRef,
			IDRefES:            idRefES,
			SiteUID:            getPropString(p, "id_espacio_proteg"),
			InspireCode:        getPropString(p, "cod_inspire"),
			Name:               getPropString(p, "nombre"),
			DesignationCode:    designationCode,
			Designation:        designation,
			ProtectionCategory: getPropString(p, "nombre_figura_proteccion_pda"),
			Group:              getPropString(p, "nb_grupo"),
			GroupID:            groupID,
			SubgroupID:         subgroupID,
			IUCNCategory:       getPropString(p, "nombre_categoria_iucn"),
			IUCNID:             iucnID,
			ScopeCode:          getPropString(p, "cod_ambito"),
			Scope:              getPropString(p, "ambito"),
			ManagingAuthority:  getPropString(p, "nombre_organismo"),
			SourceReference:    getPropString(p, "direcc_fuente_info"),
			CCAAIDs:            getPropString(p, "ids_ccaa_filtro"),
			DesignatedYear:     designatedYear,
			DecommissionedYear: getPropString(p, "anio_baja"),
			Decommissioned:     decommissioned,
			AreaHA:             areaHA,
			Description:        getPropString(p, "descripcion"),
			SourceEPSG:         sourceEPSG,
			IsRN2000:           isRN2000,
			IsENP:              isENP,
		})
	}
	var warnings []string
	if badOptional > 0 {
		warnings = append(warnings, fmt.Sprintf("%s: %d feature(s) had unparseable optional numeric/boolean attributes (omitted rather than coerced to 0/false)", layer.Key, badOptional))
	}
	return out, warnings
}

func isAllASCIIUnsignedDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseBoundedDecimalRat parses a strict RFC 8259 JSON decimal token into an exact *big.Rat
// with bounded length and exponent to prevent CPU/memory DoS and binary64 boundary rounding.
func parseBoundedDecimalRat(s string) (*big.Rat, error) {
	if len(s) == 0 || len(s) > maxDecimalTokenLen {
		return nil, errors.New("invalid decimal token")
	}
	i := 0
	if s[i] == '-' {
		i++
		if i >= len(s) {
			return nil, errors.New("invalid decimal token")
		}
	}
	if s[i] == '0' {
		i++
		if i < len(s) && s[i] >= '0' && s[i] <= '9' {
			return nil, errors.New("leading zeros are not allowed")
		}
	} else if s[i] >= '1' && s[i] <= '9' {
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	} else {
		return nil, errors.New("invalid decimal token")
	}
	if i < len(s) && s[i] == '.' {
		i++
		fracStart := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == fracStart {
			return nil, errors.New("invalid fractional decimal")
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expStart := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == expStart {
			return nil, errors.New("invalid exponent")
		}
		expVal, err := strconv.Atoi(s[expStart:i])
		if err != nil || expVal > maxDecimalAbsExponent {
			return nil, errors.New("exponent out of supported bounds")
		}
	}
	if i != len(s) {
		return nil, errors.New("unexpected trailing characters in number")
	}
	rat, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, errors.New("failed to parse decimal number")
	}
	return rat, nil
}

// ParseExactDecimalInRange validates a strict decimal token against exact [minInt, maxInt]
// (or (minInt, maxInt] when exclusiveMin is true) BEFORE converting to float64.
func ParseExactDecimalInRange(raw string, minInt, maxInt int64, exclusiveMin bool) (float64, error) {
	rat, err := parseBoundedDecimalRat(raw)
	if err != nil {
		return 0, err
	}
	minRat := new(big.Rat).SetInt64(minInt)
	maxRat := new(big.Rat).SetInt64(maxInt)
	cmpMin := rat.Cmp(minRat)
	if exclusiveMin {
		if cmpMin <= 0 {
			return 0, fmt.Errorf("value must be greater than %d", minInt)
		}
	} else {
		if cmpMin < 0 {
			return 0, fmt.Errorf("value must be at least %d", minInt)
		}
	}
	if rat.Cmp(maxRat) > 0 {
		return 0, fmt.Errorf("value must be at most %d", maxInt)
	}
	return ratToFiniteFloat64(rat)
}

// ParseExactJSONInt64 parses an exact JSON integer token (e.g. 2, 2.0, 2e0) without float64 rounding.
func ParseExactJSONInt64(raw []byte) (int64, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return 0, errors.New("empty integer token")
	}
	rat, err := parseBoundedDecimalRat(string(trimmed))
	if err != nil {
		return 0, err
	}
	if !rat.IsInt() {
		return 0, errors.New("non-integral number")
	}
	num := rat.Num()
	if !num.IsInt64() {
		return 0, errors.New("integer out of int64 range")
	}
	return num.Int64(), nil
}

// ParsePlainJSONInt64 parses a strict plain integer token without decimal point or exponent (for JSON-RPC IDs).
func ParsePlainJSONInt64(raw []byte) (int64, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return 0, errors.New("empty integer token")
	}
	if bytes.ContainsAny(trimmed, ".eE+") {
		return 0, errors.New("invalid JSON integer")
	}
	digits := trimmed
	if digits[0] == '-' {
		digits = digits[1:]
	}
	if len(digits) == 0 || (len(digits) > 1 && digits[0] == '0') {
		return 0, errors.New("invalid JSON integer")
	}
	return strconv.ParseInt(string(trimmed), 10, 64)
}

// ParseExactJSONFloat64 parses a strict finite JSON number token.
func ParseExactJSONFloat64(raw []byte) (float64, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return 0, errors.New("empty number token")
	}
	rat, err := parseBoundedDecimalRat(string(trimmed))
	if err != nil {
		return 0, err
	}
	return ratToFiniteFloat64(rat)
}
