package forestry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

func TestRequestsNeverAskForHeavyGeometry(t *testing.T) {
	f := newFakeWFS(t, replyWith(emptyPage()))
	c, ctx := f.client(), context.Background()
	run := []func() error{
		func() error { _, err := c.Forests(ctx, ForestQuery{}); return err },
		func() error { _, err := c.Vias(ctx, ViaQuery{}); return err },
		func() error { _, err := c.Wetlands(ctx, WetlandQuery{}); return err },
		func() error { _, err := c.Designations(ctx, DesignationQuery{}); return err },
		func() error { _, err := c.Inventory(ctx, InventoryQuery{}); return err },
	}
	for _, r := range run {
		if err := r(); err != nil {
			t.Fatal(err)
		}
	}
	var layers []string
	for i, q := range f.queries {
		name := q.Get("typeNames")
		layers = append(layers, name)
		attrs := strings.Split(q.Get("propertyName"), ",")
		if len(attrs) < 5 {
			t.Errorf("%s: propertyName = %q", name, attrs)
		}
		if hasGeom := slices.Contains(attrs, "geom"); hasGeom != (name == plotLayer.name) {
			t.Errorf("%s: requests geom = %v", name, hasGeom)
		}
		want := map[string]string{"service": "WFS", "version": "2.0.0", "request": "GetFeature", "outputFormat": "application/json", "srsName": "CRS:84", "startIndex": "0", "count": "20"}
		for k, v := range want {
			if q.Get(k) != v {
				t.Errorf("%s: %s = %q, want %q", name, k, q.Get(k), v)
			}
		}
		if q.Get("sortBy") == "" {
			t.Errorf("%s: paging without a sort key", name)
		}
		if q.Has("cql_filter") {
			t.Errorf("%s: unexpected filter %q", name, q.Get("cql_filter"))
		}
		if ua := f.headers[i].Get("User-Agent"); ua != "natura2000-cli/0.2 (+https://github.com/AbrahamCete/natura2000-cli)" {
			t.Errorf("User-Agent = %q", ua)
		}
	}
	want := []string{
		"propiedad_montes:propiedad_montes_2025", "vias_pecuarias:rgvp_2024", "ecosistemas:iezh",
		"convenio_internacional:RAMSAR", "convenio_internacional:MAB", "convenio_internacional:GEOPARQUE", "ifn4:ifn4parc_procesados",
	}
	if !reflect.DeepEqual(layers, want) {
		t.Errorf("layers = %v", layers)
	}
}

func TestFiltersBecomeCQL(t *testing.T) {
	f := newFakeWFS(t, replyWith(collectionJSON("0")))
	c, ctx := f.client(), context.Background()
	forests := func(q ForestQuery) func() error {
		return func() error { _, err := c.Forests(ctx, q); return err }
	}
	vias := func(q ViaQuery) func() error {
		return func() error { _, err := c.Vias(ctx, q); return err }
	}
	inventory := func(q InventoryQuery) func() error {
		return func() error { _, err := c.Inventory(ctx, q); return err }
	}
	tests := []struct {
		name string
		run  func() error
		want string
	}{
		{"accents folded", forests(ForestQuery{Name: "Peñalara"}), "strReplace(strStripAccents(monte),'\\s+',' ',true) ILIKE '%Penalara%'"},
		{"ordinal indicators folded", forests(ForestQuery{Name: "M.U.P. Nº 103 Sª"}), "strReplace(strStripAccents(monte),'\\s+',' ',true) ILIKE '%M.U.P. No 103 Sa%'"},
		{"spacing acute folded to a space", forests(ForestQuery{Name: "L´ARTOSA"}), "strReplace(strStripAccents(monte),'\\s+',' ',true) ILIKE '%L ARTOSA%'"},
		{"folding never leaves double spaces", forests(ForestQuery{Name: "A ´ B"}), "strReplace(strStripAccents(monte),'\\s+',' ',true) ILIKE '%A B%'"},
		{"quote escaped", forests(ForestQuery{Owner: "x' OR 'a"}), "strReplace(strStripAccents(titular),'\\s+',' ',true) ILIKE '%x'' OR ''a%'"},
		{"mup and ownership", forests(ForestQuery{Ownership: "public", PublicUtility: true}), "ds_titular1='Montes Públicos' AND es_mup=1"},
		{"province is a list item", forests(ForestQuery{Province: "madrid"}), "(list_nombres_nuts3='Madrid' OR list_nombres_nuts3 LIKE 'Madrid,%' OR list_nombres_nuts3 LIKE '%,Madrid' OR list_nombres_nuts3 LIKE '%,Madrid,%')"},
		{"via province code", vias(ViaQuery{Province: "Almeria", Type: "Cañada", Status: "demarcated"}), "nb_tipo_vp='Cañada' AND nb_est_vp='Deslindada' AND pro_ine=4"},
		{"municipality without its zero", vias(ViaQuery{Municipality: "4091"}), "(codigoine='04091' OR codigoine='4091')"},
		{"municipality", vias(ViaQuery{Municipality: "47186"}), "codigoine='47186'"},
		{"53xxx municipality", vias(ViaQuery{Municipality: "53073"}), "codigoine='53073'"},
		{"53xxx municipality with a province", vias(ViaQuery{Municipality: "53073", Province: "Burgos"}), "codigoine='53073' AND pro_ine=9"},
		{"53xxx plot municipality with a province", inventory(InventoryQuery{Municipality: "53073", Province: "Burgos"}), "cd_inemun='53073' AND id_pro_ine='09'"},
		{"island", forests(ForestQuery{Province: "La Gomera"}), "(list_nombres_nuts3='La Gomera' OR list_nombres_nuts3 LIKE 'La Gomera,%' OR list_nombres_nuts3 LIKE '%,La Gomera' OR list_nombres_nuts3 LIKE '%,La Gomera,%')"},
		{"island widened where only provinces exist", inventory(InventoryQuery{Province: "La Gomera"}), "id_pro_ine='38'"},
		{"species padded", inventory(InventoryQuery{Species: "21", Province: "Araba"}), "id_pro_ine='01' AND (id_sp1='021' OR id_sp2='021' OR id_sp3='021')"},
		{"point", inventory(InventoryQuery{Page: Page{Near: &Near{Lat: 40.8, Lon: -3.97, RadiusM: 1500}}}), "BBOX(geom,-3.9877785,40.7864925,-3.9522215,40.8135075,'CRS:84')"},
		{"wetland region", func() error { _, err := c.Wetlands(ctx, WetlandQuery{Region: "andalucia", Name: "dulce"}); return err },
			"(strReplace(strStripAccents(iezh_name),'\\s+',' ',true) ILIKE '%dulce%' OR strReplace(strStripAccents(iezhsub_name),'\\s+',' ',true) ILIKE '%dulce%') AND nut2=61"},
		{"designation region", func() error {
			_, err := c.Designations(ctx, DesignationQuery{Type: "geopark", Region: "Canarias"})
			return err
		}, "(ids_ccaa_filtro='70' OR ids_ccaa_filtro LIKE '70,%' OR ids_ccaa_filtro LIKE '%,70' OR ids_ccaa_filtro LIKE '%,70,%')"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.run(); err != nil {
				t.Fatal(err)
			}
			if got := f.lastCQL(); got != tt.want {
				t.Errorf("cql = %s\nwant  %s", got, tt.want)
			}
		})
	}
}

func TestDesignationTypeIsEchoedWithoutAFilter(t *testing.T) {
	f := newFakeWFS(t, replyWith(emptyPage()))
	res, err := f.client().Designations(context.Background(), DesignationQuery{Type: "MAB"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Filters["type"] != "mab" || f.hits() != 1 || f.lastCQL() != "" {
		t.Errorf("filters = %v, hits = %d, cql = %q", res.Filters, f.hits(), f.lastCQL())
	}
}

func TestIslandProvincesExpandInForestLayer(t *testing.T) {
	f := newFakeWFS(t, replyWith(emptyPage()))
	if _, err := f.client().Forests(context.Background(), ForestQuery{Province: "Baleares"}); err != nil {
		t.Fatal(err)
	}
	for _, island := range []string{"'Mallorca'", "'Menorca'", "'Ibiza y Formentera'"} {
		if !strings.Contains(f.lastCQL(), island) {
			t.Errorf("filter misses %s: %s", island, f.lastCQL())
		}
	}
}

func TestInvalidInputNeverReachesTheNetwork(t *testing.T) {
	f := newFakeWFS(t, replyWith(emptyPage()))
	c, ctx := f.client(), context.Background()
	forests := func(q ForestQuery) error { _, err := c.Forests(ctx, q); return err }
	vias := func(q ViaQuery) error { _, err := c.Vias(ctx, q); return err }
	inventory := func(q InventoryQuery) error { _, err := c.Inventory(ctx, q); return err }
	tests := map[string]error{
		"percent wildcard":     forests(ForestQuery{Name: "pi%nar"}),
		"underscore wildcard":  forests(ForestQuery{Name: "pi_nar"}),
		"star wildcard":        forests(ForestQuery{Name: "pi*"}),
		"backslash":            forests(ForestQuery{Name: `pi\nar`}),
		"semicolon":            forests(ForestQuery{Name: "a; DROP"}),
		"comment":              forests(ForestQuery{Name: "a -- b"}),
		"operator":             forests(ForestQuery{Name: "a = b"}),
		"blank":                forests(ForestQuery{Name: "   "}),
		"punctuation only":     forests(ForestQuery{Name: "..."}),
		"bidi":                 forests(ForestQuery{Name: "pi\u202enar"}),
		"zero width":           forests(ForestQuery{Name: "pi\u200bnar"}),
		"invalid utf8":         forests(ForestQuery{Name: "pi\xffnar"}),
		"too long":             forests(ForestQuery{Name: strings.Repeat("a", MaxTextRunes+1)}),
		"unknown province":     forests(ForestQuery{Province: "Lisboa"}),
		"bad ownership":        forests(ForestQuery{Ownership: "communal"}),
		"code injection":       forests(ForestQuery{Page: Page{Code: "a' OR 1=1"}}),
		"limit":                forests(ForestQuery{Page: Page{Limit: MaxLimit + 1}}),
		"offset":               forests(ForestQuery{Page: Page{Offset: -1}}),
		"radius":               forests(ForestQuery{Page: Page{Near: &Near{Lat: 40, Lon: -3}}}),
		"outside Spain":        forests(ForestQuery{Page: Page{Near: &Near{Lat: 50, Lon: -3, RadiusM: 1}}}),
		"via type":             vias(ViaQuery{Type: "autopista"}),
		"municipality":         vias(ViaQuery{Municipality: "99999"}),
		"municipality 54":      vias(ViaQuery{Municipality: "54001"}),
		"province mismatch":    vias(ViaQuery{Municipality: "47186", Province: "Madrid"}),
		"species":              inventory(InventoryQuery{Species: "000"}),
		"inventory code shape": inventory(InventoryQuery{Page: Page{Code: "28-0003"}}),
	}
	for name, err := range tests {
		var ve *ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: err = %v, want a validation error", name, err)
		}
	}
	if f.hits() != 0 {
		t.Errorf("invalid input caused %d requests", f.hits())
	}
}

func TestForestNormalizationIsHonest(t *testing.T) {
	zeroArea := strings.NewReplacer(`"sup_mup":151.9469`, `"sup_mup":0`, `"cmup":44`, `"cmup":"x"`).Replace(forestProps)
	f := newFakeWFS(t, replyWith(collectionJSON("2", featureJSON(forestLayer, 1, forestProps), featureJSON(forestLayer, 2, zeroArea))))
	res, err := f.client().Forests(context.Background(), ForestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	first := res.Records[0]
	if first.DeclaredOn != "1862-12-31" {
		t.Errorf("DeclaredOn = %q, want the local calendar date", first.DeclaredOn)
	}
	if !reflect.DeepEqual(first.Provinces, []string{"Ávila", "Segovia"}) {
		t.Errorf("Provinces = %v", first.Provinces)
	}
	if first.PublicUtility == nil || !*first.PublicUtility || first.CatalogueAreaHa == nil || *first.CatalogueAreaHa != 151.9469 {
		t.Errorf("record = %+v", first)
	}
	raw, _ := json.Marshal(first)
	for _, absent := range []string{"elenco", "demarcated", "boundary_marked", "certified", "catalogue_resolved_on"} {
		if strings.Contains(string(raw), `"`+absent+`"`) {
			t.Errorf("blank attribute %s is present: %s", absent, raw)
		}
	}
	second := res.Records[1]
	if second.CatalogueAreaHa != nil || second.CatalogueNumber != nil {
		t.Errorf("unrecorded values were fabricated: %+v", second)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "1 malformed") {
		t.Errorf("Warnings = %v", res.Warnings)
	}
	if res.RetrievedAt != "2026-12-25T10:00:00Z" || res.Source.Transport != TransportLocalLoopbackOverride ||
		res.Source.Attribution != "IEPNB / MITECO" || res.Source.LicenseURL != LicenseURL || res.Source.ReuseNoticeURL != ReuseNoticeURL {
		t.Errorf("provenance = %q %+v", res.RetrievedAt, res.Source)
	}
}

func TestViaNormalizationPadsINECodes(t *testing.T) {
	f := newFakeWFS(t, replyWith(collectionJSON("1", featureJSON(viaLayer, 1, viaProps))))
	res, err := f.client().Vias(context.Background(), ViaQuery{})
	if err != nil {
		t.Fatal(err)
	}
	v := res.Records[0]
	if v.MunicipalityCode != "04091" || v.ProvinceCode != "04" || v.RoyalDroveRoad != "" || v.Notes != "" {
		t.Errorf("record = %+v", v)
	}
}

func TestWetlandSubunits(t *testing.T) {
	whole := `{"iezh_code":"IH120001","iezh_name":"AGÜERIA","iezh_sup":2.62,"iezhsub_code":" ","iezhsub_name":" ","iezhsub_sup":2.62,"nut2":12}`
	sub := `{"iezh_code":"IH120006","iezh_name":"COBIJERO","iezh_sup":0.53,"iezhsub_code":"S1","iezhsub_name":" ","iezhsub_sup":0.17,"nut2":12}`
	f := newFakeWFS(t, replyWith(collectionJSON("2", featureJSON(wetlandLayer, 1, whole), featureJSON(wetlandLayer, 2, sub))))
	res, err := f.client().Wetlands(context.Background(), WetlandQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if w := res.Records[0]; w.SubunitAreaHa != nil || w.Region != "Asturias" {
		t.Errorf("wetland = %+v", w)
	}
	if w := res.Records[1]; w.SubunitCode != "S1" || w.SubunitAreaHa == nil || *w.SubunitAreaHa != 0.17 {
		t.Errorf("subunit = %+v", w)
	}
}

func TestPlotNormalization(t *testing.T) {
	props := `{"id_pro_ine":"28","nombre_provicia":"Madrid","cd_estadillo":"0003","id_clase":"A","id_subclase":"1","cd_inemun":"28143","id_sp1":"021","nm_o1":9,"id_e1":4,"id_sp2":"0","nm_o2":0,"id_e2":0,"id_sp3":"0","nm_biomasa":0,"nm_fccarb":60}`
	withPoint := strings.Replace(featureJSON(plotLayer, 1, props), `"geometry":null`, `"geometry":{"type":"Point","coordinates":[-3.5,41.1]}`, 1)
	f := newFakeWFS(t, replyWith(collectionJSON("2", withPoint, featureJSON(plotLayer, 2, props))))
	res, err := f.client().Inventory(context.Background(), InventoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	p := res.Records[0]
	if p.Code != "28-0003-A-1" || p.Lat == nil || *p.Lat != 41.1 || *p.Lon != -3.5 {
		t.Errorf("plot = %+v", p)
	}
	if len(p.Species) != 1 || p.Species[0].Code != "021" || *p.Species[0].OccupancyTenths != 9 {
		t.Errorf("Species = %+v", p.Species)
	}
	if p.BiomassTHa == nil || *p.BiomassTHa != 0 {
		t.Error("a measured zero was dropped")
	}
	if p.CarbonTHa != nil {
		t.Error("a missing value was fabricated")
	}
	if q := res.Records[1]; q.Lat != nil || q.Lon != nil {
		t.Errorf("plot without geometry has coordinates: %+v", q)
	}
	// The displayed code must work as an exact filter.
	if _, err := f.client().Inventory(context.Background(), InventoryQuery{Page: Page{Code: p.Code}}); err != nil {
		t.Fatal(err)
	}
	if want := "id_pro_ine='28' AND cd_estadillo='0003' AND id_clase='A' AND id_subclase='1'"; f.lastCQL() != want {
		t.Errorf("cql = %s", f.lastCQL())
	}
}

func TestTotalsAndTruncation(t *testing.T) {
	row := featureJSON(forestLayer, 1, forestProps)
	yes, no := true, false
	tests := []struct {
		name      string
		body      string
		offset    int
		matched   *int
		truncated *bool
		next      *int
		warning   string
	}{
		{"more pages", collectionJSON("5", row), 2, ptr(5), &yes, ptr(3), ""},
		{"last page", collectionJSON("3", row), 2, ptr(3), &no, nil, ""},
		{"no match", collectionJSON("0"), 0, ptr(0), &no, nil, "does not prove"},
		{"past the end", collectionJSON("3"), 9, ptr(3), &no, nil, "past the last"},
		{"unknown total", collectionJSON(`"unknown"`, row), 0, nil, nil, nil, "did not report a total"},
		{"null total", collectionJSON(`null`, row), 0, nil, nil, nil, "did not report a total"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeWFS(t, replyWith(tt.body))
			res, err := f.client().Forests(context.Background(), ForestQuery{Page: Page{Offset: tt.offset}})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(res.NumberMatched, tt.matched) || !reflect.DeepEqual(res.Truncated, tt.truncated) || !reflect.DeepEqual(res.NextOffset, tt.next) {
				raw, _ := json.Marshal(res)
				t.Errorf("result = %s", raw)
			}
			if got := strings.Join(res.Warnings, " "); (tt.warning == "") != (got == "") || !strings.Contains(got, tt.warning) {
				t.Errorf("warnings = %q", got)
			}
		})
	}
}

func ptr(n int) *int { return &n }

func TestInconsistentOrUnsafeBodiesAreRejected(t *testing.T) {
	row := featureJSON(forestLayer, 1, forestProps)
	ok := collectionJSON("1", row)
	tests := map[string]string{
		"count mismatch":     strings.Replace(ok, `"numberReturned":1`, `"numberReturned":2`, 1),
		"matched too low":    strings.Replace(ok, `"numberMatched":1`, `"numberMatched":0`, 1),
		"matched but empty":  collectionJSON("4"),
		"negative total":     strings.Replace(ok, `"numberMatched":1`, `"numberMatched":-1`, 1),
		"fractional total":   strings.Replace(ok, `"numberMatched":1`, `"numberMatched":1.5`, 1),
		"other layer":        strings.Replace(ok, "propiedad_montes_2025.1", "rn2000_2024.1", 1),
		"no features":        `{"type":"FeatureCollection","numberMatched":0}`,
		"wrong type":         strings.Replace(ok, "FeatureCollection", "Topology", 1),
		"duplicate key":      strings.Replace(ok, `"cmup":44`, `"cmup":44,"cmup":45`, 1),
		"case variant":       strings.Replace(ok, `"titular":`, `"Titular":`, 1),
		"unpaired surrogate": strings.Replace(ok, "TEVERGA", `\ud800`, 1),
		"too deep":           strings.Replace(ok, `"crs":null`, `"crs":`+strings.Repeat("[", 20)+strings.Repeat("]", 20), 1),
		"trailing data":      ok + "{}",
		"truncated":          ok[:len(ok)-5],
		"invalid utf8":       strings.Replace(ok, "TEVERGA", "\xff", 1),
		"not json":           "service temporarily broken",
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			var ue *UpstreamError
			if err := anyForest(newFakeWFS(t, replyWith(body)).client()); !errors.As(err, &ue) {
				t.Fatalf("err = %v, want an upstream error", err)
			}
		})
	}
	if err := anyForest(newFakeWFS(t, replyWith(ok)).client()); err != nil {
		t.Fatalf("the unmodified body must be accepted: %v", err)
	}
}

func TestCodeMissIsNotFound(t *testing.T) {
	c := newFakeWFS(t, replyWith(emptyPage())).client()
	var nf *NotFoundError
	if _, err := c.Vias(context.Background(), ViaQuery{Page: Page{Code: "47186010107"}}); !errors.As(err, &nf) {
		t.Fatalf("err = %v", err)
	}
}

// TestDesignationsPageAcrossLayers walks a combined list page by page.
func TestDesignationsPageAcrossLayers(t *testing.T) {
	sizes := map[string]int{"RAMSAR": 3, "MAB": 0, "GEOPARQUE": 2}
	f := newFakeWFS(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		_, name, _ := strings.Cut(q.Get("typeNames"), ":")
		start, _ := strconv.Atoi(q.Get("startIndex"))
		count, _ := strconv.Atoi(q.Get("count"))
		var rows []string
		for i := start; i < sizes[name] && len(rows) < count; i++ {
			rows = append(rows, featureJSON(designationLayer(name), i, `{"nombre":"`+name+strconv.Itoa(i)+`","dado_de_baja":0}`))
		}
		_, _ = io.WriteString(w, collectionJSON(strconv.Itoa(sizes[name]), rows...))
	})
	var got []string
	for offset := 0; ; {
		res, err := f.client().Designations(context.Background(), DesignationQuery{Page: Page{Limit: 2, Offset: offset}})
		if err != nil {
			t.Fatal(err)
		}
		if *res.NumberMatched != 5 {
			t.Fatalf("NumberMatched = %d", *res.NumberMatched)
		}
		for _, d := range res.Records {
			got = append(got, d.Type+":"+d.Name)
			if d.Withdrawn == nil || *d.Withdrawn {
				t.Errorf("Withdrawn = %v", d.Withdrawn)
			}
		}
		if res.NextOffset == nil {
			break
		}
		offset = *res.NextOffset
	}
	want := []string{"ramsar:RAMSAR0", "ramsar:RAMSAR1", "ramsar:RAMSAR2", "geopark:GEOPARQUE0", "geopark:GEOPARQUE1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("records = %v", got)
	}
}

func TestLayerCatalogListsOnlyForestryLayers(t *testing.T) {
	catalog := New(iepnb.NewClient()).Layers()
	if len(catalog.Layers) != 7 {
		t.Fatalf("layers = %d", len(catalog.Layers))
	}
	for _, l := range catalog.Layers {
		if strings.Contains(l.WFSLayer, "RN2000") || strings.Contains(l.WFSLayer, "ENP") {
			t.Errorf("%s belongs to the protected-area layers", l.WFSLayer)
		}
	}
}

func TestIslandFilterSaysWhenItCoversTheWholeProvince(t *testing.T) {
	f := newFakeWFS(t, replyWith(emptyPage()))
	c, ctx := f.client(), context.Background()
	const note = "stores provinces, not islands"
	forests, err := c.Forests(ctx, ForestQuery{Province: "Tenerife"})
	if err != nil {
		t.Fatal(err)
	}
	if forests.Filters["province"] != "Tenerife" || strings.Contains(strings.Join(forests.Warnings, " "), note) {
		t.Errorf("forests: filters = %v, warnings = %v", forests.Filters, forests.Warnings)
	}
	vias, err := c.Vias(ctx, ViaQuery{Province: "Tenerife"})
	if err != nil {
		t.Fatal(err)
	}
	if vias.Filters["province"] != "Santa Cruz de Tenerife" || !strings.Contains(strings.Join(vias.Warnings, " "), note) {
		t.Errorf("vias: filters = %v, warnings = %v", vias.Filters, vias.Warnings)
	}
	plots, err := c.Inventory(ctx, InventoryQuery{Province: "Tenerife", Municipality: "38001"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plots.Warnings, " "), note) {
		t.Errorf("inventory warnings = %v", plots.Warnings)
	}
}

func TestTextOutputCollapsesWhitespace(t *testing.T) {
	row := strings.Replace(forestProps, `"titular":"AYUNTAMIENTO DE TEVERGA"`, `"titular":"  CASTELO GRANDE E  PEDREGAL\r\n\r\nE BOLANTÓN\r\n"`, 1)
	f := newFakeWFS(t, replyWith(collectionJSON("1", featureJSON(forestLayer, 1, row))))
	res, err := f.client().Forests(context.Background(), ForestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Records[0].Owner; got != "CASTELO GRANDE E PEDREGAL E BOLANTÓN" {
		t.Errorf("Owner = %q", got)
	}
}

func TestPlotPlaceholderZerosAreOmitted(t *testing.T) {
	zero, height := 0.0, 7.7
	six := 6
	tests := []struct {
		name             string
		props            string
		diameter, height *float64
		fuel             *int
	}{
		{"zeros with trees", `{"nm_npies":128.9,"nm_dg":0,"nm_hdom":0,"id_modcomb":6}`, nil, nil, &six},
		{"only the diameter is a placeholder", `{"nm_npies":128.9,"nm_dg":0,"nm_hdom":7.7,"id_modcomb":0}`, nil, &height, nil},
		{"treeless plot keeps its zeros", `{"nm_npies":0,"nm_dg":0,"nm_hdom":0,"id_modcomb":0,"desc_modcomb":"No procede"}`, &zero, &zero, nil},
		{"unknown tree count keeps its zeros", `{"nm_npies":null,"nm_dg":0,"nm_hdom":0}`, &zero, &zero, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeWFS(t, replyWith(collectionJSON("1", featureJSON(plotLayer, 1, tt.props))))
			res, err := f.client().Inventory(context.Background(), InventoryQuery{})
			if err != nil {
				t.Fatal(err)
			}
			p := res.Records[0]
			if !reflect.DeepEqual(p.MeanDiameterMM, tt.diameter) || !reflect.DeepEqual(p.DominantHeightM, tt.height) || !reflect.DeepEqual(p.FuelModel, tt.fuel) {
				raw, _ := json.Marshal(p)
				t.Errorf("plot = %s", raw)
			}
		})
	}
}

func TestInventoryWarnsThatUnitsAreInferred(t *testing.T) {
	f := newFakeWFS(t, replyWith(collectionJSON("1", featureJSON(plotLayer, 1, `{"nm_npies":1}`))))
	res, err := f.client().Inventory(context.Background(), InventoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(res.Warnings, " "), "units are inferred") {
		t.Errorf("Warnings = %v", res.Warnings)
	}
}

func TestPlaceholderViaCodeIsNotACode(t *testing.T) {
	row := strings.Replace(viaProps, "04091002801", "00000000000", 1)
	f := newFakeWFS(t, replyWith(collectionJSON("1", featureJSON(viaLayer, 1, row))))
	res, err := f.client().Vias(context.Background(), ViaQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if v := res.Records[0]; v.Code != "" || v.Name != "CAÑADA REAL" {
		t.Errorf("record = %+v", v)
	}
	var nf *NotFoundError
	if _, err := f.client().Vias(context.Background(), ViaQuery{Page: Page{Code: "00000000000"}}); !errors.As(err, &nf) {
		t.Errorf("err = %v, want not found", err)
	}
	var ve *ValidationError
	if _, err := f.client().Vias(context.Background(), ViaQuery{Page: Page{Code: "00000000000"}, Type: "autopista"}); !errors.As(err, &ve) {
		t.Errorf("err = %v, want a validation error first", err)
	}
}
