package forestry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/AbrahamCete/natura2000-cli/internal/jsonx"
)

type feature struct {
	Type       string                     `json:"type"`
	ID         string                     `json:"id"`
	Geometry   json.RawMessage            `json:"geometry"`
	Properties map[string]json.RawMessage `json:"properties"`
}

type collection struct {
	Type           string          `json:"type"`
	Features       []feature       `json:"features"`
	NumberMatched  json.RawMessage `json:"numberMatched"`
	NumberReturned json.RawMessage `json:"numberReturned"`
}

var collectionKeys = []string{
	"type", "features", "numberMatched", "numberReturned", "totalFeatures", "timeStamp", "crs",
	"id", "geometry", "geometry_name", "properties", "coordinates", "bbox", "links",
}

// page is one decoded and cross-checked upstream page.
type page struct {
	features []feature
	matched  *int // nil when upstream did not report a total
}

func malformed(l layer, detail string) error {
	return &UpstreamError{Message: fmt.Sprintf("malformed IEPNB response for %s: %s", l.name, detail)}
}

// decodePage validates the body in one streaming pass and then checks that its counters agree
// with its content, because every total shown to the user comes from those counters.
func decodePage(ctx context.Context, l layer, body []byte, offset, limit int) (*page, error) {
	err := jsonx.Validate(ctx, body, jsonx.Options{
		MaxDepth:            16,
		MaxTokens:           100_000,
		MaxKeys:             128,
		MaxTotalMembers:     50_000,
		MaxKeyBytes:         128,
		CaseInsensitiveKeys: true,
		ReservedKeys:        append(append([]string(nil), collectionKeys...), l.attributes...),
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var ve *jsonx.ValidationError
		if errors.As(err, &ve) {
			return nil, malformed(l, "JSON safety validation failed: "+ve.Message)
		}
		return nil, malformed(l, "JSON safety validation failed")
	}
	var c collection
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, malformed(l, "unexpected JSON structure")
	}
	if c.Type != "FeatureCollection" || c.Features == nil {
		return nil, malformed(l, "expected a FeatureCollection with a features array")
	}
	if len(c.Features) > limit {
		return nil, malformed(l, "more features than requested")
	}
	_, typeName, _ := strings.Cut(l.name, ":")
	for _, f := range c.Features {
		if f.Type != "Feature" || f.Properties == nil {
			return nil, malformed(l, "a feature has no properties")
		}
		if !strings.HasPrefix(f.ID, typeName+".") {
			return nil, malformed(l, "a feature belongs to another layer")
		}
	}
	returned, err := parseCount(c.NumberReturned)
	if err != nil {
		return nil, malformed(l, "invalid numberReturned")
	}
	if returned != nil && *returned != len(c.Features) {
		return nil, malformed(l, "numberReturned does not match the features array")
	}
	matched, err := parseCount(c.NumberMatched)
	if err != nil {
		return nil, malformed(l, "invalid numberMatched")
	}
	if matched != nil {
		if len(c.Features) > 0 && *matched < offset+len(c.Features) {
			return nil, malformed(l, "numberMatched is lower than the records returned")
		}
		if len(c.Features) == 0 && limit > 0 && *matched > offset {
			return nil, malformed(l, "numberMatched reports records that were not returned")
		}
	}
	return &page{features: c.Features, matched: matched}, nil
}

// parseCount returns nil for an absent count, null, or the WFS value "unknown".
func parseCount(raw json.RawMessage) (*int, error) {
	if len(raw) == 0 || jsonx.IsNull(raw) || string(raw) == `"unknown"` {
		return nil, nil
	}
	n, err := jsonx.ParseExactJSONInt64(raw)
	if err != nil || n < 0 || n > math.MaxInt32 {
		return nil, errors.New("invalid count")
	}
	v := int(n)
	return &v, nil
}

// props reads optional attributes. Blank strings and nulls are absent values; a value of the
// wrong type is dropped and counted, so the caller can report it instead of inventing one.
type props struct {
	raw map[string]json.RawMessage
	bad *int
}

func (p props) value(name string) (json.RawMessage, bool) {
	raw, ok := p.raw[name]
	if !ok || jsonx.IsNull(raw) {
		return nil, false
	}
	return raw, true
}

// isCollapsible excludes U+0085: it is a control character that upstream does not treat as a
// space either, so it stays in the value and is escaped on output.
func isCollapsible(r rune) bool { return unicode.IsSpace(r) && r != 0x85 }

// text returns a value with its line breaks and repeated spaces collapsed, as searches see it.
func (p props) text(name string) string {
	raw, ok := p.value(name)
	if !ok {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.Join(strings.FieldsFunc(strings.TrimSpace(s), isCollapsible), " ")
		}
	} else if _, err := parseDecimalRat(string(raw)); err == nil {
		return string(raw)
	}
	*p.bad++
	return ""
}

func (p props) number(name string) *float64 {
	token := p.text(name)
	if token == "" {
		return nil
	}
	if r, err := parseDecimalRat(token); err == nil && r.Sign() >= 0 {
		if f, err := ratToFloat(r); err == nil {
			return &f
		}
	}
	*p.bad++ // no attribute of these layers can be negative
	return nil
}

func (p props) integer(name string) *int {
	token := p.text(name)
	if token == "" {
		return nil
	}
	if r, err := parseDecimalRat(token); err == nil && r.IsInt() && r.Sign() >= 0 && r.Num().IsInt64() && r.Num().Int64() <= math.MaxInt32 {
		v := int(r.Num().Int64())
		return &v
	}
	*p.bad++
	return nil
}

// flag maps 1 to true and 0 to false. Null stays absent.
func (p props) flag(name string) *bool {
	n := p.integer(name)
	if n == nil {
		return nil
	}
	if *n > 1 {
		*p.bad++
		return nil
	}
	v := *n == 1
	return &v
}

func (p props) list(name string) []string {
	var out []string
	for _, item := range strings.Split(p.text(name), ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func (p props) paddedCode(name string, width int) string {
	s := p.text(name)
	if !allDigits(s) {
		return s
	}
	return padCode(s, width)
}

func positive(v *float64) *float64 {
	if v == nil || *v == 0 {
		return nil
	}
	return v
}

// calendarDate undoes an upstream time-zone shift: dates are stored at local midnight in Spain
// and published in UTC, so 31 December appears as 30 December at 23:00.
func (p props) calendarDate(name string) string {
	s := p.text(name)
	if s == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		*p.bad++
		return ""
	}
	return t.UTC().Add(2 * time.Hour).Format(time.DateOnly)
}

func normalizeForest(p props, _ feature) Forest {
	return Forest{
		Code:           p.text("cd_monte"),
		PropertyID:     p.text("id_propfor"),
		Name:           p.text("monte"),
		RegionalCode:   p.text("monte_ca"),
		Elenco:         p.text("elenco"),
		Provinces:      p.list("list_nombres_nuts3"),
		Owner:          p.text("titular"),
		OwnershipClass: p.text("nombre_propiedad"),
		LegalStatus:    p.text("nombre_afeccion"),
		PublicUtility:  p.flag("es_mup"),
		// Upstream stores 0 when no area was recorded, including for catalogued forests.
		CatalogueAreaHa:     positive(p.number("sup_mup")),
		CatalogueNumber:     p.integer("cmup"),
		MappedAreaHa:        positive(p.number("sup_carto")),
		DeclaredOn:          p.calendarDate("fc_declar"),
		CatalogueResolvedOn: p.text("fc_resolu_mup"),
		CatalogueResolution: p.text("doc_resolu_mup"),
		Demarcated:          p.flag("es_des"),
		BoundaryMarked:      p.flag("es_amoj"),
		ManagementBoard:     p.flag("es_junta"),
		Certified:           p.flag("es_c_gfs"),
		CertificationScheme: p.text("nombre_c_gfs"),
	}
}

// isPlaceholderCode reports the all-zero code that upstream gives to unrelated drove roads.
func isPlaceholderCode(code string) bool { return code != "" && strings.Trim(code, "0") == "" }

func normalizeVia(p props, _ feature) Via {
	v := Via{
		Code:             p.text("id_cod_vp"),
		Name:             p.text("nb_via"),
		Type:             p.text("nb_tipo_vp"),
		Status:           p.text("nb_est_vp"),
		NationalNetwork:  p.text("nb_rnvp"),
		LengthM:          p.number("nm_long"),
		MunicipalityCode: p.paddedCode("codigoine", 5),
		Province:         p.text("pro_n_ine"),
		ProvinceCode:     p.paddedCode("pro_ine", 2),
		Region:           p.text("nut2_nom"),
		ClassifiedOn:     p.text("fc_clasif"),
		Notes:            p.text("ds_obs"),
	}
	if id := p.integer("id_canada"); id != nil && *id != 0 {
		v.RoyalDroveRoad = p.text("nb_canada")
	}
	if isPlaceholderCode(v.Code) {
		v.Code = ""
	}
	return v
}

func normalizeWetland(p props, _ feature) Wetland {
	w := Wetland{
		Code:          p.text("iezh_code"),
		Name:          p.text("iezh_name"),
		AreaHa:        positive(p.number("iezh_sup")),
		SubunitCode:   p.text("iezhsub_code"),
		SubunitName:   p.text("iezhsub_name"),
		SubunitAreaHa: positive(p.number("iezhsub_sup")),
		RegionCode:    p.text("nut2"),
	}
	if w.SubunitCode == "" {
		w.SubunitAreaHa = nil // upstream repeats the wetland area when there is no subunit
	}
	w.Region = regionName(w.RegionCode)
	return w
}

func normalizeDesignation(kind string) func(props, feature) Designation {
	return func(p props, _ feature) Designation {
		return Designation{
			Type:           kind,
			Code:           p.text("id_ref"),
			NationalCode:   p.text("id_ref_es"),
			SiteID:         p.text("id_espacio_proteg"),
			InspireCode:    p.text("cod_inspire"),
			Name:           p.text("nombre"),
			Figure:         p.text("nombre_figura_proteccion_pda"),
			Regions:        p.list("nombres_ccaa_filtro"),
			Scope:          p.text("ambito"),
			DesignatedYear: p.integer("anio_alta"),
			Withdrawn:      p.flag("dado_de_baja"),
			WithdrawnYear:  p.text("anio_baja"),
			OfficialAreaHa: positive(p.number("superficie_oficial")),
		}
	}
}

func normalizePlot(p props, f feature) Plot {
	out := Plot{
		Estadillo:           p.text("cd_estadillo"),
		Class:               p.text("id_clase"),
		Subclass:            p.text("id_subclase"),
		Stratum:             p.text("id_estrato"),
		Province:            p.text("nombre_provicia"), // upstream spelling
		ProvinceCode:        p.paddedCode("id_pro_ine", 2),
		MunicipalityCode:    p.paddedCode("cd_inemun", 5),
		CanopyCoverPct:      p.integer("nm_fccarb"),
		TreesPerHa:          p.number("nm_npies"),
		SaplingsPerHa:       p.number("nm_npiesmen"),
		BasalAreaM2Ha:       p.number("nm_abas"),
		VolumeOverBarkM3Ha:  p.number("nm_vcc"),
		VolumeUnderBarkM3Ha: p.number("nm_vsc"),
		AnnualIncrementM3Ha: p.number("nm_iavc"),
		FirewoodM3Ha:        p.number("nm_vle"),
		BiomassTHa:          p.number("nm_biomasa"),
		CarbonTHa:           p.number("nm_carbono"),
		MeanDiameterMM:      p.number("nm_dg"),
		DominantHeightM:     p.number("nm_hdom"),
		TreeSpeciesCount:    p.number("nm_nesparb"),
		ShrubSpeciesCount:   p.number("nm_nespmat"),
		DeadwoodDM3Ha:       p.number("v_total_madera_muerta"),
		FuelModel:           p.integer("id_modcomb"),
		FuelModelText:       p.text("desc_modcomb"),
	}
	// Trees have a diameter and a height, so a zero next to a positive tree count means that the
	// value was not recorded. Without trees, zero is a real result.
	if out.TreesPerHa != nil && *out.TreesPerHa > 0 {
		out.MeanDiameterMM = positive(out.MeanDiameterMM)
		out.DominantHeightM = positive(out.DominantHeightM)
	}
	if out.FuelModel != nil && *out.FuelModel == 0 {
		out.FuelModel = nil // models start at 1; upstream describes 0 as "No procede"
	}
	if out.ProvinceCode != "" && out.Estadillo != "" && out.Class != "" && out.Subclass != "" {
		out.Code = strings.Join([]string{out.ProvinceCode, out.Estadillo, out.Class, out.Subclass}, "-")
	}
	for i := 1; i <= 3; i++ {
		n := strconv.Itoa(i)
		code := p.text("id_sp" + n)
		if strings.Trim(code, "0") == "" {
			continue // "0" marks an unused species slot
		}
		out.Species = append(out.Species, PlotSpecies{Code: code, OccupancyTenths: p.integer("nm_o" + n), DevelopmentStage: p.integer("id_e" + n)})
	}
	out.Lon, out.Lat = pointCoordinates(f.Geometry, p.bad)
	return out
}

func pointCoordinates(raw json.RawMessage, bad *int) (lon, lat *float64) {
	if len(raw) == 0 || jsonx.IsNull(raw) {
		return nil, nil
	}
	var g struct {
		Type        string    `json:"type"`
		Coordinates []float64 `json:"coordinates"`
	}
	if json.Unmarshal(raw, &g) != nil || g.Type != "Point" || len(g.Coordinates) < 2 ||
		math.Abs(g.Coordinates[0]) > 180 || math.Abs(g.Coordinates[1]) > 90 {
		*bad++
		return nil, nil
	}
	return &g.Coordinates[0], &g.Coordinates[1]
}
