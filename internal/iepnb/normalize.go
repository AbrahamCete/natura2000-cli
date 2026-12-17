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

	wgs84SemiMajorM          = 6378137.0
	wgs84Flattening          = 1.0 / 298.257223563
	wgs84EccSq               = wgs84Flattening * (2.0 - wgs84Flattening)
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
	javaArrayTokenRe  = regexp.MustCompile(`(^|[^0-9A-Za-z_\[])(\[+(?:[BCDFIJSZ]|L[A-Za-z_$][A-Za-z0-9_.$]*;)@[0-9a-fA-F]{1,16})($|[^0-9A-Za-z_])`)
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

	topLevelReserved = map[string]string{
		"type":           "type",
		"features":       "features",
		"numbermatched":  "numberMatched",
		"numberreturned": "numberReturned",
		"totalfeatures":  "totalFeatures",
		"links":          "links",
		"bbox":           "bbox",
		"crs":            "crs",
		"timestamp":      "timeStamp",
	}
	linkReserved = map[string]string{
		"rel":      "rel",
		"href":     "href",
		"type":     "type",
		"title":    "title",
		"hreflang": "hreflang",
	}
	featureReserved = map[string]string{
		"type":          "type",
		"id":            "id",
		"geometry":      "geometry",
		"properties":    "properties",
		"bbox":          "bbox",
		"geometry_name": "geometry_name",
	}
	geometryReserved = map[string]string{
		"type":        "type",
		"coordinates": "coordinates",
		"geometries":  "geometries",
		"bbox":        "bbox",
	}
	knownPropertyNames = func() map[string]string {
		m := make(map[string]string, 40)
		for _, p := range rn2000Layer.PropertyNames {
			m[strings.ToLower(p)] = p
		}
		for _, p := range enpLayer.PropertyNames {
			m[strings.ToLower(p)] = p
		}
		return m
	}()

	// ValidRN2000Types lists canonical and alias inputs accepted for RN2000 designation type filtering.
	ValidRN2000Types = []string{"A", "B", "C", "zepa", "lic", "zec", "both"}
	// ValidScopes lists canonical and alias inputs accepted for terrestrial/marine scope filtering.
	ValidScopes = []string{"terrestre", "marino", "mixto", "terrestrial", "marine", "mixed"}
	// ValidDatasets lists accepted dataset selectors for exact site code lookup.
	ValidDatasets = []string{"all", "rn2000", "enp"}
)

var sourceIEPNB = SourceInfo{
	Name:           "Ministerio para la Transicion Ecologica y el Reto Demografico (MITECO) — Inventario Espanol del Patrimonio Natural y de la Biodiversidad (IEPNB)",
	Service:        "GeoServer WFS 2.0.0 (OGC) — normalized non-geometry extract",
	URL:            DefaultBaseURL,
	License:        "CC BY 4.0 (unless otherwise indicated by IEPNB reuse notice)",
	LicenseURL:     "https://creativecommons.org/licenses/by/4.0/",
	ReuseNoticeURL: "https://iepnb.gob.es/aviso-legal",
	Note:           "Normalized non-geometry attribute extract from MITECO IEPNB WFS; RN2000/ENP reference datasets are also distributed via MITECO Banco de Datos de la Naturaleza.",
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
	if len(trimmed) < minSiteCodeLen || len(trimmed) > maxSiteCodeLen || !siteCodeRe.MatchString(trimmed) || !hasASCIIAlphaNum(trimmed) {
		return "", &ValidationError{Message: fmt.Sprintf("invalid site code %q: must be %d-%d ASCII alphanumeric, '-' or '_' characters with at least one letter or digit (e.g. ES0000024 or ES702001)", trimmed, minSiteCodeLen, maxSiteCodeLen)}
	}
	return strings.ToUpper(trimmed), nil
}

func hasASCIIAlphaNum(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			return true
		}
	}
	return false
}

// ValidateCQLSearchText strictly validates a user-supplied CQL ILIKE text term pre-I/O:
// rejects empty/whitespace, invalid UTF-8, wildcard characters (%, _, *), SQL/CQL operators and comments,
// control/BiDi/invisible filler characters, and punctuation-only (empty-folding) terms lacking any letter or digit.
// Parentheses and combining diacritic marks (NFD accents) are allowed because values are escaped inside single-quoted CQL literals.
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
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBiDiOrLineSep(r) || isInvisibleOrFillerRune(r) {
			return "", &ValidationError{Message: fmt.Sprintf("%s contains forbidden control, bidirectional, or invisible characters", fieldName)}
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlphaNum = true
			continue
		}
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r {
		case ' ', '-', '\'', '`', '.', '/', ',', '·', '+', '&', '(', ')':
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

func isInvisibleOrFillerRune(r rune) bool {
	if unicode.Is(unicode.Cf, r) {
		return true
	}
	switch r {
	case 0x115f, 0x1160, 0x17b4, 0x17b5, 0x180e, 0x200b, 0x200c, 0x200d, 0x2060,
		0x2800, 0x3164, 0xfeff, 0xffa0:
		return true
	}
	return unicode.IsSpace(r) && r != ' ' && r != '\t' && r != '\r' && r != '\n'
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

// ComputeWGS84BBox computes a conservative WGS84 ellipsoidal bounding box [minLon, minLat, maxLon, maxLat]
// around (lat, lon) with half-width at least distanceMeters along both meridian and parallel arcs,
// rounding limits outward to 7 decimal degrees (~1.1 cm resolution) so tolerances never undershoot on WGS 84.
func ComputeWGS84BBox(lat, lon, distanceMeters float64) [4]float64 {
	rad := math.Pi / 180.0
	absLatRad := math.Abs(lat) * rad

	// Meridional radius M(phi) increases monotonically with |phi|.
	// Evaluate M at the lowest |phi| reachable within the upper-bound equator radius M(0)
	// so both north and south meridional arcs are provably >= distanceMeters on WGS 84.
	mEq := wgs84SemiMajorM * (1.0 - wgs84EccSq)
	dLatUpperRad := distanceMeters / mEq
	lowLatRad := absLatRad - dLatUpperRad
	if lowLatRad < 0 {
		lowLatRad = 0
	}
	sinLow := math.Sin(lowLatRad)
	mMin := wgs84SemiMajorM * (1.0 - wgs84EccSq) / math.Pow(1.0-wgs84EccSq*sinLow*sinLow, 1.5)
	dLatRad := distanceMeters / mMin
	dLat := dLatRad / rad

	// Parallel radius N(phi)*cos(phi) decreases with |phi|.
	// Evaluate at the poleward latitude edge of the box so the east-west width is >= distanceMeters everywhere in the box.
	highLatRad := absLatRad + dLatRad
	if highLatRad > math.Pi/2.0 {
		highLatRad = math.Pi / 2.0
	}
	sinHigh := math.Sin(highLatRad)
	nHigh := wgs84SemiMajorM / math.Sqrt(1.0-wgs84EccSq*sinHigh*sinHigh)
	cosHigh := math.Cos(highLatRad)
	if cosHigh < 0.01 {
		cosHigh = 0.01
	}
	dLon := (distanceMeters / (nHigh * cosHigh)) / rad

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

// scrubWFSString removes leading/trailing whitespace, literal "null" sentinels, and actual JVM
// array-identity descriptors (e.g. "[Ljava.lang.Integer;@599c6460", "[[I@deadbeef") at safe token
// boundaries while preserving adjacent punctuation and unrelated text like "[Lago]@Centro".
func scrubWFSString(s string) string {
	t := strings.TrimSpace(s)
	if t == "" || strings.EqualFold(t, "null") {
		return ""
	}
	for {
		replaced := javaArrayTokenRe.ReplaceAllString(t, "$1$3")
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
	ID            string
	HasProperties bool
	Properties    map[string]rawProp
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

func checkReservedCaseVariant(key string, reserved map[string]string) error {
	if canon, ok := reserved[strings.ToLower(key)]; ok && key != canon {
		return fmt.Errorf("noncanonical case variant %q of reserved GeoJSON member %q", key, canon)
	}
	return nil
}

func parseHex4Bytes(b []byte) (uint16, bool) {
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
// literal (key or value) contains an unpaired UTF-16 surrogate escape (\uD800..\uDFFF).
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
		u1, ok := parseHex4Bytes(raw[i+2 : i+6])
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
			u2, ok2 := parseHex4Bytes(raw[i+8 : i+12])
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

// parseFeatureCollectionStrict parses and validates a GeoJSON FeatureCollection in a single streaming pass:
// rejects unpaired UTF-16 surrogates, duplicate keys (including escaped equivalents), and noncanonical case
// aliases of reserved GeoJSON/WFS members across every scope (including skipped and clipped records), enforces
// consistent container depth/token/feature caps, validates Feature & Geometry structure per RFC 7946, retains
// at most maxRetain features in memory, and reconciles declared counts against wire counts before clipping.
func parseFeatureCollectionStrict(ctx context.Context, raw []byte, label string, maxRetain int) (*parsedCollection, error) {
	if hasUnpairedUTF16Surrogate(raw) {
		return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s contained invalid unpaired UTF-16 surrogate escape", label)}
	}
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

	// Root FeatureCollection object is container depth 1.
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
		if err := checkReservedCaseVariant(key, topLevelReserved); err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s rejected: %v", label, err)}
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
			nextFound, err := readStreamLinks(tb, dec, 2)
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
	if matchedPtr != nil && totalFeaturesPtr != nil && *matchedPtr != *totalFeaturesPtr {
		return nil, &UpstreamError{
			Message: fmt.Sprintf("IEPNB WFS %s returned contradictory counts: totalFeatures=%d disagrees with numberMatched=%d", label, *totalFeaturesPtr, *matchedPtr),
		}
	}
	if totalFeaturesPtr != nil && *totalFeaturesPtr < wireCount {
		return nil, &UpstreamError{
			Message: fmt.Sprintf("IEPNB WFS %s returned contradictory counts: totalFeatures=%d is less than wire feature count %d", label, *totalFeaturesPtr, wireCount),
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
	tok, err := tb.next(dec)
	if err != nil {
		return false, err
	}
	if tok == nil {
		return false, nil
	}
	if depth > maxJSONDepth {
		return false, errors.New("JSON nesting depth exceeded")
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
		id, ok := itemTok.(json.Delim)
		if !ok || id != '{' {
			return false, errors.New("links items must be JSON objects")
		}
		if depth+1 > maxJSONDepth {
			return false, errors.New("JSON nesting depth exceeded")
		}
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
			if err := checkReservedCaseVariant(k, linkReserved); err != nil {
				return false, err
			}
			seen[k] = struct{}{}
			switch k {
			case "rel":
				vt, err := tb.next(dec)
				if err != nil {
					return false, err
				}
				rs, ok := vt.(string)
				if !ok {
					return false, errors.New("link rel must be a string")
				}
				if strings.EqualFold(strings.TrimSpace(rs), "next") {
					hasNext = true
				}
			case "href", "type", "title", "hreflang":
				vt, err := tb.next(dec)
				if err != nil {
					return false, err
				}
				if _, ok := vt.(string); !ok {
					return false, fmt.Errorf("link %s must be a string", k)
				}
			default:
				if err := skipAndValidateStreamValue(tb, dec, depth+1); err != nil {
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
	// Root FeatureCollection = 1, features array = 2, Feature object = 3.
	seen := make(map[string]struct{}, 6)
	var (
		fid           string
		sawFeatureTyp bool
		sawGeometry   bool
		sawProps      bool
		hasPropsObj   bool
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
		if err := checkReservedCaseVariant(key, featureReserved); err != nil {
			return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] rejected: %v", label, idx, err)}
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
			sawGeometry = true
			if err := validateStreamGeometry(tb, dec, label, idx, 4, true); err != nil {
				return rawFeature{}, err
			}

		case "properties":
			sawProps = true
			p, isObj, err := readStreamProperties(tb, dec, label, idx, 4, retain)
			if err != nil {
				return rawFeature{}, err
			}
			hasPropsObj = isObj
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
	if !sawGeometry {
		return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] is missing geometry member", label, idx)}
	}
	if !sawProps {
		return rawFeature{}, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] is missing properties member", label, idx)}
	}
	if retain && props == nil {
		props = map[string]rawProp{}
	}
	return rawFeature{ID: fid, HasProperties: hasPropsObj, Properties: props}, nil
}

type geoCoordShape struct {
	empty      bool
	depth      int // 0 if empty [], 1=position, 2=line/multipoint, 3=polygon/multiline, 4=multipolygon
	minLeafLen int
	minDim2Len int
}

func readGeoCoordArray(tb *tokenBudget, dec *json.Decoder, depth int) (geoCoordShape, error) {
	if depth > maxJSONDepth {
		return geoCoordShape{}, errors.New("JSON nesting depth exceeded")
	}
	tok, err := tb.next(dec)
	if err != nil {
		return geoCoordShape{}, err
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '[' {
		return geoCoordShape{}, errors.New("coordinates must be a JSON array")
	}
	return parseGeoCoordContents(tb, dec, depth)
}

func parseGeoCoordContents(tb *tokenBudget, dec *json.Decoder, depth int) (geoCoordShape, error) {
	if depth > maxJSONDepth {
		return geoCoordShape{}, errors.New("JSON nesting depth exceeded")
	}
	count := 0
	sawNumber := false
	sawSubArray := false
	childDepth := -1
	minLeaf := math.MaxInt
	minDim2 := math.MaxInt

	for dec.More() {
		tok, err := tb.next(dec)
		if err != nil {
			return geoCoordShape{}, err
		}
		count++
		switch v := tok.(type) {
		case json.Number:
			if sawSubArray {
				return geoCoordShape{}, errors.New("mixed coordinates array")
			}
			if _, err := ParseExactJSONFloat64([]byte(v)); err != nil {
				return geoCoordShape{}, errors.New("non-finite coordinate number")
			}
			sawNumber = true
		case json.Delim:
			if v != '[' || sawNumber {
				return geoCoordShape{}, errors.New("invalid nested coordinate token")
			}
			sawSubArray = true
			sub, err := parseGeoCoordContents(tb, dec, depth+1)
			if err != nil {
				return geoCoordShape{}, err
			}
			if sub.empty {
				// Empty nested array inside coordinates is invalid for positions/rings/lines.
				return geoCoordShape{}, errors.New("empty nested coordinate array")
			}
			if childDepth == -1 {
				childDepth = sub.depth
			} else if childDepth != sub.depth {
				return geoCoordShape{}, errors.New("inconsistent coordinate nesting depth")
			}
			if sub.minLeafLen < minLeaf {
				minLeaf = sub.minLeafLen
			}
			if sub.depth == 2 {
				if sub.minDim2Len < minDim2 {
					minDim2 = sub.minDim2Len
				}
			} else if sub.depth > 2 && sub.minDim2Len < minDim2 {
				minDim2 = sub.minDim2Len
			}
		default:
			return geoCoordShape{}, errors.New("coordinates must contain only finite numbers or nested arrays")
		}
	}
	endT, err := tb.next(dec)
	if err != nil {
		return geoCoordShape{}, err
	}
	if ed, ok := endT.(json.Delim); !ok || ed != ']' {
		return geoCoordShape{}, errors.New("unterminated coordinates array")
	}

	if count == 0 {
		return geoCoordShape{empty: true, depth: 0}, nil
	}
	if sawNumber {
		if count < 2 {
			return geoCoordShape{}, errors.New("GeoJSON position must have at least 2 numbers")
		}
		return geoCoordShape{depth: 1, minLeafLen: count, minDim2Len: math.MaxInt}, nil
	}
	thisDepth := childDepth + 1
	if thisDepth > 4 {
		return geoCoordShape{}, errors.New("GeoJSON coordinates nesting exceeds MultiPolygon depth")
	}
	if thisDepth == 2 {
		minDim2 = count
	}
	return geoCoordShape{depth: thisDepth, minLeafLen: minLeaf, minDim2Len: minDim2}, nil
}

func validateGeoCoordShapeForType(geomType string, shape geoCoordShape) error {
	switch geomType {
	case "Point":
		if shape.empty || shape.depth != 1 || shape.minLeafLen < 2 {
			return errors.New("Point coordinates must be a position of at least 2 numbers")
		}
	case "MultiPoint":
		if !shape.empty && (shape.depth != 2 || shape.minLeafLen < 2) {
			return errors.New("MultiPoint coordinates must be an array of positions")
		}
	case "LineString":
		if shape.empty || shape.depth != 2 || shape.minDim2Len < 2 || shape.minLeafLen < 2 {
			return errors.New("LineString coordinates must be an array of at least 2 positions")
		}
	case "MultiLineString":
		if !shape.empty && (shape.depth != 3 || shape.minDim2Len < 2 || shape.minLeafLen < 2) {
			return errors.New("MultiLineString coordinates must be an array of LineString coordinate arrays")
		}
	case "Polygon":
		if !shape.empty && (shape.depth != 3 || shape.minDim2Len < 4 || shape.minLeafLen < 2) {
			return errors.New("Polygon coordinates must be an array of linear rings with at least 4 positions")
		}
	case "MultiPolygon":
		if !shape.empty && (shape.depth != 4 || shape.minDim2Len < 4 || shape.minLeafLen < 2) {
			return errors.New("MultiPolygon coordinates must be an array of Polygon coordinate arrays")
		}
	}
	return nil
}

func validateStreamGeometry(tb *tokenBudget, dec *json.Decoder, label string, idx, depth int, allowNull bool) error {
	tok, err := tb.next(dec)
	if err != nil {
		return err
	}
	if tok == nil {
		if allowNull {
			return nil // null geometry is normal for WFS non-geometry propertyName projections
		}
		return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry contained null nested geometry", label, idx)}
	}
	if depth > maxJSONDepth {
		return errors.New("JSON nesting depth exceeded")
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry must be null or a GeoJSON object", label, idx)}
	}
	seen := make(map[string]struct{}, 4)
	var (
		geomType      string
		validType     bool
		sawCoords     bool
		coordShape    geoCoordShape
		sawGeometries bool
	)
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
		if err := checkReservedCaseVariant(k, geometryReserved); err != nil {
			return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry rejected: %v", label, idx, err)}
		}
		seen[k] = struct{}{}

		switch k {
		case "type":
			vt, err := tb.next(dec)
			if err != nil {
				return err
			}
			ts, ok := vt.(string)
			if !ok || !validGeoGeomTypes[ts] {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry has invalid GeoJSON type", label, idx)}
			}
			geomType = ts
			validType = true

		case "coordinates":
			sawCoords = true
			cs, err := readGeoCoordArray(tb, dec, depth+1)
			if err != nil {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry has invalid coordinates: %v", label, idx, err)}
			}
			coordShape = cs

		case "geometries":
			sawGeometries = true
			gtok, err := tb.next(dec)
			if err != nil {
				return err
			}
			gd, ok := gtok.(json.Delim)
			if !ok || gd != '[' {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry.geometries must be an array", label, idx)}
			}
			if depth+1 > maxJSONDepth {
				return errors.New("JSON nesting depth exceeded")
			}
			for dec.More() {
				if err := validateStreamGeometry(tb, dec, label, idx, depth+2, false); err != nil {
					return err
				}
			}
			gend, err := tb.next(dec)
			if err != nil {
				return err
			}
			if ged, ok := gend.(json.Delim); !ok || ged != ']' {
				return errors.New("unterminated geometries array")
			}

		default:
			if err := skipAndValidateStreamValue(tb, dec, depth); err != nil {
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
	if geomType == "GeometryCollection" {
		if !sawGeometries || sawCoords {
			return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry GeometryCollection requires geometries array without coordinates", label, idx)}
		}
		return nil
	}
	if !sawCoords || sawGeometries {
		return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry %s requires coordinates without geometries", label, idx, geomType)}
	}
	if err := validateGeoCoordShapeForType(geomType, coordShape); err != nil {
		return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].geometry %s invalid: %v", label, idx, geomType, err)}
	}
	return nil
}

func readStreamProperties(tb *tokenBudget, dec *json.Decoder, label string, idx, depth int, retain bool) (map[string]rawProp, bool, error) {
	tok, err := tb.next(dec)
	if err != nil {
		return nil, false, err
	}
	if tok == nil {
		return nil, false, nil
	}
	if depth > maxJSONDepth {
		return nil, false, errors.New("JSON nesting depth exceeded")
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return nil, false, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].properties must be an object or null", label, idx)}
	}
	seen := make(map[string]struct{}, 16)
	var props map[string]rawProp
	if retain {
		props = make(map[string]rawProp, 16)
	}
	for dec.More() {
		kt, err := tb.next(dec)
		if err != nil {
			return nil, false, err
		}
		k, ok := kt.(string)
		if !ok {
			return nil, false, errors.New("expected string key in properties")
		}
		if _, dup := seen[k]; dup {
			return nil, false, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].properties contained duplicate JSON member", label, idx)}
		}
		if err := checkReservedCaseVariant(k, knownPropertyNames); err != nil {
			return nil, false, &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d].properties rejected: %v", label, idx, err)}
		}
		seen[k] = struct{}{}

		vt, err := tb.next(dec)
		if err != nil {
			return nil, false, err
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
				return nil, false, err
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
		return nil, false, err
	}
	if ed, ok := endT.(json.Delim); !ok || ed != '}' {
		return nil, false, errors.New("unterminated properties object")
	}
	return props, true, nil
}

// skipAndValidateStreamValue skips one JSON value that is a direct child of a container at containerDepth.
// Scalars do not increase nesting depth; opening a child container ({ or [) enters containerDepth+1.
func skipAndValidateStreamValue(tb *tokenBudget, dec *json.Decoder, containerDepth int) error {
	tok, err := tb.next(dec)
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); ok {
		return skipDelimited(tb, dec, d, containerDepth+1)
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
			if err := skipAndValidateStreamValue(tb, dec, depth); err != nil {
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
			if err := skipAndValidateStreamValue(tb, dec, depth); err != nil {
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

// getPropBoolOrFlag parses an optional boolean or 0/1 integer flag strictly into *bool.
func getPropBoolOrFlag(props map[string]rawProp, key string) (*bool, bool) {
	p, ok := props[key]
	if !ok || p.kind == propNull {
		return nil, false
	}
	if p.kind == propBool {
		v := p.bval
		return &v, false
	}
	return getPropFlagBool(props, key)
}

func checkIntRange(v *int, bad bool, minVal, maxVal int) (*int, bool) {
	if bad || v == nil {
		return v, bad
	}
	if *v < minVal || *v > maxVal {
		return nil, true
	}
	return v, false
}

func checkNonNegativeFloat(v *float64, bad bool) (*float64, bool) {
	if bad || v == nil {
		return v, bad
	}
	if *v < 0 {
		return nil, true
	}
	return v, false
}

func normalizeSiteFeatures(layer LayerInfo, raw []rawFeature) ([]SiteRecord, []string) {
	out := make([]SiteRecord, 0, len(raw))
	badOptional := 0
	decommissionedCount := 0
	nonOfficialCount := 0
	membershipContradictionCount := 0

	for _, rf := range raw {
		p := rf.Properties
		recordID, b1 := getPropInt(p, "id")
		groupID, b2 := getPropInt(p, "id_grupo")
		subgroupID, b3 := getPropInt(p, "id_subgrupo")
		iucnID, b4 := getPropInt(p, "id_iucn")
		designatedYear, b5 := getPropInt(p, "anio_alta")
		decommissioned, b6 := getPropFlagBool(p, "dado_de_baja")
		areaHA, b7 := checkNonNegativeFloat(getPropFloat(p, "superficie_ha"))
		sourceEPSG, b8 := getPropInt(p, "epsg_origen")
		isRN2000, b9 := getPropBool(p, "es_rn2000")
		isENP, b10 := getPropBool(p, "es_enp")
		isOfficial, b11 := getPropBoolOrFlag(p, "es_oficial")

		// Apply narrow domain checks to optional numeric fields (warn and omit rather than inventing zero).
		recordID, b1 = checkIntRange(recordID, b1, 0, math.MaxInt)
		groupID, b2 = checkIntRange(groupID, b2, 0, math.MaxInt)
		subgroupID, b3 = checkIntRange(subgroupID, b3, 0, math.MaxInt)
		iucnID, b4 = checkIntRange(iucnID, b4, 0, math.MaxInt)
		designatedYear, b5 = checkIntRange(designatedYear, b5, 1800, 2100)
		sourceEPSG, b8 = checkIntRange(sourceEPSG, b8, 1, 999999)

		if b1 || b2 || b3 || b4 || b5 || b6 || b7 || b8 || b9 || b10 || b11 {
			badOptional++
		}

		idRef := getPropString(p, "id_ref")
		idRefES := getPropString(p, "id_ref_es")
		decommYear := getPropString(p, "anio_baja")

		if (decommissioned != nil && *decommissioned) || decommYear != "" {
			decommissionedCount++
		}
		if isOfficial != nil && !*isOfficial {
			nonOfficialCount++
		}
		if layer.Dataset == "rn2000" && isRN2000 != nil && !*isRN2000 {
			membershipContradictionCount++
		}
		if layer.Dataset == "enp" && isENP != nil && !*isENP {
			membershipContradictionCount++
		}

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
			DecommissionedYear: decommYear,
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
		warnings = append(warnings, fmt.Sprintf("%s: %d feature(s) had unparseable or out-of-range optional numeric/boolean attributes (omitted rather than coerced to 0/false)", layer.Key, badOptional))
	}
	if decommissionedCount > 0 {
		warnings = append(warnings, fmt.Sprintf("%s: %d feature(s) marked decommissioned/inactive (dado_de_baja or anio_baja set)", layer.Key, decommissionedCount))
	}
	if nonOfficialCount > 0 {
		warnings = append(warnings, fmt.Sprintf("%s: %d feature(s) marked non-official (es_oficial=false)", layer.Key, nonOfficialCount))
	}
	if membershipContradictionCount > 0 {
		flagName := "es_rn2000"
		if layer.Dataset == "enp" {
			flagName = "es_enp"
		}
		warnings = append(warnings, fmt.Sprintf("%s: %d feature(s) reported contradictory layer membership (%s=false)", layer.Key, membershipContradictionCount, flagName))
	}
	return out, warnings
}

// validateLayerSites verifies checkable layer identity and rejects duplicate feature identities within a single layer response.
func validateLayerSites(layer LayerInfo, sites []SiteRecord) error {
	seenFIDs := make(map[string]struct{}, len(sites))
	for i, s := range sites {
		if s.FeatureID != "" {
			if _, dup := seenFIDs[s.FeatureID]; dup {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s returned duplicate feature ID %q in one response", layer.Key, s.FeatureID)}
			}
			seenFIDs[s.FeatureID] = struct{}{}

			lowerFID := strings.ToLower(s.FeatureID)
			if layer.Dataset == "rn2000" && (strings.HasPrefix(lowerFID, "enp_") || strings.HasPrefix(lowerFID, "enp.")) {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] (%q) belongs to foreign ENP layer", layer.Key, i, s.FeatureID)}
			}
			if layer.Dataset == "enp" && (strings.HasPrefix(lowerFID, "rn2000_") || strings.HasPrefix(lowerFID, "rn2000.") || strings.HasPrefix(lowerFID, "rn.")) {
				return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] (%q) belongs to foreign RN2000 layer", layer.Key, i, s.FeatureID)}
			}
		}
		if layer.Dataset == "rn2000" && s.IsENP != nil && *s.IsENP && (s.IsRN2000 == nil || !*s.IsRN2000) {
			return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] reported foreign ENP membership without RN2000 membership", layer.Key, i)}
		}
		if layer.Dataset == "enp" && s.IsRN2000 != nil && *s.IsRN2000 && (s.IsENP == nil || !*s.IsENP) {
			return &UpstreamError{Message: fmt.Sprintf("IEPNB WFS %s feature[%d] reported foreign RN2000 membership without ENP membership", layer.Key, i)}
		}
	}
	return nil
}

// foldLatinBasic lowercases and strips basic Latin/Spanish diacritics and NFD combining marks
// for conservative filter-fidelity verification without attempting full Unicode collation.
func foldLatinBasic(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r {
		case 'á', 'à', 'ä', 'â', 'ã', 'å':
			b.WriteByte('a')
		case 'é', 'è', 'ë', 'ê':
			b.WriteByte('e')
		case 'í', 'ì', 'ï', 'î':
			b.WriteByte('i')
		case 'ó', 'ò', 'ö', 'ô', 'õ':
			b.WriteByte('o')
		case 'ú', 'ù', 'ü', 'û':
			b.WriteByte('u')
		case 'ñ':
			b.WriteByte('n')
		case 'ç':
			b.WriteByte('c')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func containsFolded(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	return strings.Contains(foldLatinBasic(haystack), foldLatinBasic(needle))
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
