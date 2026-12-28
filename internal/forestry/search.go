package forestry

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// filterSet collects CQL terms together with a readable echo of the active filters.
type filterSet struct {
	terms []string
	echo  map[string]string
	notes []string // warnings about how a filter was applied
}

func (f *filterSet) add(name, shown, cql string) {
	if f.echo == nil {
		f.echo = map[string]string{}
	}
	f.echo[name] = shown
	if cql != "" { // the designation type selects a layer instead of adding a term
		f.terms = append(f.terms, cql)
	}
}

func (f *filterSet) text(name, raw string, attrs ...string) error {
	if raw == "" {
		return nil
	}
	text, err := cleanText(raw, name)
	if err != nil {
		return err
	}
	terms := make([]string, len(attrs))
	for i, a := range attrs {
		terms[i] = cqlContains(a, text)
	}
	f.add(name, text, cqlAny(terms...))
	return nil
}

func (f *filterSet) choice(name, raw, attr string, choices []choice) error {
	if raw == "" {
		return nil
	}
	c, err := pick(raw, name, choices)
	if err != nil {
		return err
	}
	f.add(name, c.key, cqlEquals(attr, c.value))
	return nil
}

func (f *filterSet) code(code string, attrs ...string) {
	if code == "" {
		return
	}
	terms := make([]string, len(attrs))
	for i, a := range attrs {
		terms[i] = cqlEquals(a, code)
	}
	f.add("code", code, cqlAny(terms...))
}

// municipality matches codes stored with or without their leading zero.
func (f *filterSet) municipality(raw, attr string) (string, error) {
	if raw == "" {
		return "", nil
	}
	code, err := cleanMunicipality(raw)
	if err != nil {
		return "", err
	}
	cql := cqlEquals(attr, code)
	if code[0] == '0' {
		cql = cqlAny(cql, cqlEquals(attr, code[1:]))
	}
	f.add("municipality", code, cql)
	return code, nil
}

func checkSameProvince(p province, municipality string) error {
	if strings.HasPrefix(municipality, "53") {
		return nil // these upstream codes do not carry their province
	}
	if municipality != "" && municipality[:2] != p.code {
		return &ValidationError{Message: fmt.Sprintf("municipality %s is not in the province of %s", municipality, p.name)}
	}
	return nil
}

// wholeProvince warns when an island was requested from a layer that only knows its province.
func (f *filterSet) wholeProvince(p province) {
	if p.island != "" {
		f.notes = append(f.notes, fmt.Sprintf("This layer stores provinces, not islands: %s was searched as the whole province of %s.", p.island, p.name))
	}
}

func (f *filterSet) region(raw string, cql func(code string) string) error {
	if raw == "" {
		return nil
	}
	r, err := lookupRegion(raw)
	if err != nil {
		return err
	}
	f.add("region", r.name, cql(r.code))
	return nil
}

func (f *filterSet) cql(near *Near) string {
	terms := f.terms
	if near != nil {
		terms = append(append([]string(nil), terms...), cqlBBox(*near))
	}
	return strings.Join(terms, " AND ")
}

// Forests searches forest properties, including the public-utility catalogue.
func (c *Client) Forests(ctx context.Context, q ForestQuery) (*Result[Forest], error) {
	pg, err := q.Page.validated()
	if err != nil {
		return nil, err
	}
	var f filterSet
	f.code(pg.Code, "cd_monte", "id_propfor")
	if err := f.text("name", q.Name, "monte"); err != nil {
		return nil, err
	}
	if err := f.text("owner", q.Owner, "titular"); err != nil {
		return nil, err
	}
	if err := f.choice("ownership", q.Ownership, "ds_titular1", ownershipChoices); err != nil {
		return nil, err
	}
	if q.Province != "" {
		p, err := lookupProvince(q.Province)
		if err != nil {
			return nil, err
		}
		var terms []string
		for _, name := range p.namesInForestLayer() {
			terms = append(terms, cqlListHas("list_nombres_nuts3", name))
		}
		shown := p.name
		if p.island != "" {
			shown = p.island
		}
		f.add("province", shown, cqlAny(terms...))
	}
	if q.PublicUtility {
		f.add("public_utility", "true", "es_mup=1")
	}
	return search(ctx, c, "forests", pg, f, []source[Forest]{{forestLayer, normalizeForest}})
}

// Vias searches drove roads.
func (c *Client) Vias(ctx context.Context, q ViaQuery) (*Result[Via], error) {
	pg, err := q.Page.validated()
	if err != nil {
		return nil, err
	}
	var f filterSet
	f.code(pg.Code, "id_cod_vp")
	if err := f.text("name", q.Name, "nb_via"); err != nil {
		return nil, err
	}
	if err := f.choice("type", q.Type, "nb_tipo_vp", viaTypeChoices); err != nil {
		return nil, err
	}
	if err := f.choice("status", q.Status, "nb_est_vp", viaStatusChoices); err != nil {
		return nil, err
	}
	municipality, err := f.municipality(q.Municipality, "codigoine")
	if err != nil {
		return nil, err
	}
	if q.Province != "" {
		p, err := lookupProvince(q.Province)
		if err != nil {
			return nil, err
		}
		if err := checkSameProvince(p, municipality); err != nil {
			return nil, err
		}
		f.add("province", p.name, "pro_ine="+strings.TrimPrefix(p.code, "0"))
		f.wholeProvince(p)
	}
	if isPlaceholderCode(pg.Code) {
		return nil, &NotFoundError{Message: fmt.Sprintf("%q is an upstream placeholder shared by unrelated drove roads, not a record code", pg.Code)}
	}
	return search(ctx, c, "vias", pg, f, []source[Via]{{viaLayer, normalizeVia}})
}

// Wetlands searches the Spanish wetland inventory.
func (c *Client) Wetlands(ctx context.Context, q WetlandQuery) (*Result[Wetland], error) {
	pg, err := q.Page.validated()
	if err != nil {
		return nil, err
	}
	var f filterSet
	f.code(pg.Code, "iezh_code")
	if err := f.text("name", q.Name, "iezh_name", "iezhsub_name"); err != nil {
		return nil, err
	}
	if err := f.region(q.Region, func(code string) string { return "nut2=" + code }); err != nil {
		return nil, err
	}
	return search(ctx, c, "wetlands", pg, f, []source[Wetland]{{wetlandLayer, normalizeWetland}})
}

// Designations searches Ramsar sites, biosphere reserves, and geoparks. Without a type, the
// three layers are paged as one list in that order.
func (c *Client) Designations(ctx context.Context, q DesignationQuery) (*Result[Designation], error) {
	pg, err := q.Page.validated()
	if err != nil {
		return nil, err
	}
	var f filterSet
	f.code(pg.Code, "id_ref", "id_ref_es", "id_espacio_proteg")
	if err := f.text("name", q.Name, "nombre"); err != nil {
		return nil, err
	}
	if err := f.region(q.Region, func(code string) string { return cqlListHas("ids_ccaa_filtro", code) }); err != nil {
		return nil, err
	}
	wanted := ""
	if q.Type != "" {
		picked, err := pick(q.Type, "type", []choice{{"ramsar", "ramsar"}, {"mab", "biosphere"}, {"geopark", "geoparque"}})
		if err != nil {
			return nil, err
		}
		wanted = picked.key
		f.add("type", wanted, "")
	}
	var sources []source[Designation]
	for _, d := range designationLayers {
		if wanted == "" || wanted == d.kind {
			sources = append(sources, source[Designation]{d.layer, normalizeDesignation(d.kind)})
		}
	}
	return search(ctx, c, "designations", pg, f, sources)
}

// Inventory searches processed IFN4 plots.
func (c *Client) Inventory(ctx context.Context, q InventoryQuery) (*Result[Plot], error) {
	pg, err := q.Page.validated()
	if err != nil {
		return nil, err
	}
	var f filterSet
	if pg.Code != "" {
		parts := strings.Split(pg.Code, "-")
		if len(parts) != 4 || !allDigits(parts[0]) || len(parts[0]) != 2 {
			return nil, &ValidationError{Message: "an inventory code has the form province-estadillo-class-subclass, such as 28-0003-A-1"}
		}
		f.add("code", pg.Code, strings.Join([]string{
			cqlEquals("id_pro_ine", parts[0]), cqlEquals("cd_estadillo", parts[1]),
			cqlEquals("id_clase", parts[2]), cqlEquals("id_subclase", parts[3]),
		}, " AND "))
	}
	municipality, err := f.municipality(q.Municipality, "cd_inemun")
	if err != nil {
		return nil, err
	}
	if q.Province != "" {
		p, err := lookupProvince(q.Province)
		if err != nil {
			return nil, err
		}
		if err := checkSameProvince(p, municipality); err != nil {
			return nil, err
		}
		f.add("province", p.name, cqlEquals("id_pro_ine", p.code))
		f.wholeProvince(p)
	}
	if q.Species != "" {
		species, err := cleanSpecies(q.Species)
		if err != nil {
			return nil, err
		}
		f.add("species", species, cqlAny(cqlEquals("id_sp1", species), cqlEquals("id_sp2", species), cqlEquals("id_sp3", species)))
	}
	return search(ctx, c, "inventory", pg, f, []source[Plot]{{plotLayer, normalizePlot}})
}

// source is one layer of a search with its record normalizer.
type source[T any] struct {
	layer     layer
	normalize func(props, feature) T
}

// search pages through the sources as one concatenated list.
func search[T any](ctx context.Context, c *Client, dataset string, pg Page, f filterSet, sources []source[T]) (*Result[T], error) {
	ctx, cancel := withDefaultTimeout(ctx)
	defer cancel()
	res := &Result[T]{
		Dataset: dataset,
		Filters: f.echo,
		Near:    nearEcho(pg.Near),
		Offset:  pg.Offset,
		Limit:   pg.Limit,
		Records: []T{},
		Source:  makeSource(c.Loopback()),
	}
	cql := f.cql(pg.Near)
	total, totalKnown, bad := 0, true, 0
	for _, src := range sources {
		res.WFSLayers = append(res.WFSLayers, src.layer.name)
		offset := max(0, pg.Offset-total)
		// A limit of 0 still returns numberMatched, which later layers and the total need.
		limit := pg.Limit - len(res.Records)
		got, err := c.fetchPage(ctx, src.layer, cql, offset, limit)
		if err != nil {
			return nil, err
		}
		for _, ft := range got.features {
			res.Records = append(res.Records, src.normalize(props{raw: ft.Properties, bad: &bad}, ft))
		}
		if got.matched == nil {
			if len(sources) > 1 {
				return nil, malformed(src.layer, "no total reported, so several layers cannot be paged as one list (search one type at a time)")
			}
			totalKnown = false
			break
		}
		total += *got.matched
	}
	res.NumberReturned = len(res.Records)
	if totalKnown {
		res.NumberMatched = &total
		end := pg.Offset + res.NumberReturned
		truncated := end < total
		res.Truncated = &truncated
		if truncated {
			res.NextOffset = &end
		}
	}
	res.Warnings = append(f.notes, warnings(dataset, pg, res.NumberMatched, res.NumberReturned, bad)...)
	if pg.Code != "" && res.NumberMatched != nil && total == 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no %s record matches code %q with the given filters", dataset, pg.Code)}
	}
	res.RetrievedAt = c.now().UTC().Format(time.RFC3339)
	return res, nil
}

// InventoryUnitsNote is shown wherever inventory measurements are described or returned.
const InventoryUnitsNote = "IFN4 measurement units are inferred from the published inventory, because the upstream service does not state them."

func warnings(dataset string, pg Page, matched *int, returned, bad int) []string {
	var out []string
	switch {
	case matched == nil:
		out = append(out, "IEPNB did not report a total, so it is unknown whether more records exist.")
	case *matched == 0:
		out = append(out, "No record matched. Coverage varies by region (see 'natura2000 layers'), so this does not prove that none exists.")
	case returned == 0:
		out = append(out, fmt.Sprintf("The offset is past the last of %d matching records.", *matched))
	}
	if dataset == "inventory" && pg.Near != nil {
		out = append(out, "Plots without coordinates never match a point filter.")
	}
	if dataset == "inventory" && returned > 0 {
		out = append(out, InventoryUnitsNote)
	}
	if bad > 0 {
		out = append(out, fmt.Sprintf("%d malformed optional values were omitted.", bad))
	}
	return out
}

func (c *Client) fetchPage(ctx context.Context, l layer, cql string, offset, limit int) (*page, error) {
	q := url.Values{
		"service":      {"WFS"},
		"version":      {"2.0.0"},
		"request":      {"GetFeature"},
		"outputFormat": {"application/json"},
		"srsName":      {"CRS:84"},
		"typeNames":    {l.name},
		"propertyName": {strings.Join(l.attributes, ",")},
		"sortBy":       {l.sortBy},
		"startIndex":   {strconv.Itoa(offset)},
		"count":        {strconv.Itoa(limit)},
	}
	if cql != "" {
		q.Set("cql_filter", cql)
	}
	body, err := c.get(ctx, q, l.name)
	if err != nil {
		return nil, err
	}
	return decodePage(ctx, l, body, offset, limit)
}
