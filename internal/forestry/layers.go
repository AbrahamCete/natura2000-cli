package forestry

import "github.com/AbrahamCete/natura2000-cli/internal/iepnb"

// layer describes one upstream feature type and the only attributes requested from it.
type layer struct {
	name       string // qualified WFS type name
	attributes []string
	sortBy     string // unique key, so that paging is stable
}

// Polygon and line geometries are never requested: one feature can exceed 600 KB.
var (
	forestLayer = layer{
		name: "propiedad_montes:propiedad_montes_2025",
		attributes: []string{
			"id_propfor", "cd_monte", "monte", "monte_ca", "elenco", "nombre_propiedad", "nombre_afeccion",
			"sup_mup", "sup_carto", "fc_declar", "list_nombres_nuts3", "titular", "es_mup", "cmup",
			"fc_resolu_mup", "doc_resolu_mup", "es_des", "es_amoj", "es_junta", "es_c_gfs", "nombre_c_gfs",
		},
		sortBy: "id",
	}
	viaLayer = layer{
		name: "vias_pecuarias:rgvp_2024",
		attributes: []string{
			"id_cod_vp", "nb_via", "nb_tipo_vp", "nb_est_vp", "nb_rnvp", "id_canada", "nb_canada",
			"nm_long", "ds_obs", "fc_clasif", "codigoine", "nut2_nom", "pro_ine", "pro_n_ine",
		},
		sortBy: "id",
	}
	plotLayer = layer{
		name: "ifn4:ifn4parc_procesados",
		attributes: []string{
			"id_pro_ine", "nombre_provicia", "cd_estadillo", "id_clase", "id_subclase", "id_estrato", "cd_inemun",
			"id_sp1", "nm_o1", "id_e1", "id_sp2", "nm_o2", "id_e2", "id_sp3", "nm_o3", "id_e3",
			"nm_fccarb", "nm_npies", "nm_npiesmen", "nm_abas", "nm_vcc", "nm_vsc", "nm_iavc", "nm_vle",
			"nm_biomasa", "nm_carbono", "nm_dg", "nm_hdom", "nm_nesparb", "nm_nespmat",
			"v_total_madera_muerta", "id_modcomb", "desc_modcomb",
			"geom", // a single point per plot
		},
		// objectid repeats across plots, so it cannot order pages.
		sortBy: "id_pro_ine,cd_estadillo,id_clase,id_subclase",
	}
	wetlandLayer = layer{
		name:       "ecosistemas:iezh",
		attributes: []string{"iezh_code", "iezh_name", "iezh_sup", "iezhsub_code", "iezhsub_name", "iezhsub_sup", "nut2"},
		sortBy:     "id",
	}
	designationLayers = []struct {
		kind  string
		layer layer
	}{
		{"ramsar", designationLayer("RAMSAR")},
		{"mab", designationLayer("MAB")},
		{"geopark", designationLayer("GEOPARQUE")},
	}
)

func designationLayer(name string) layer {
	return layer{
		name: "convenio_internacional:" + name,
		attributes: []string{
			"id_espacio_proteg", "id_ref", "id_ref_es", "nombre", "nombres_ccaa_filtro", "ambito", "cod_inspire",
			"dado_de_baja", "anio_alta", "anio_baja", "superficie_oficial", "nombre_figura_proteccion_pda",
		},
		sortBy: "id",
	}
}

// LayerInfo documents one supported layer for the offline catalog.
type LayerInfo struct {
	WFSLayer        string `json:"wfs_layer"`
	Command         string `json:"command"`
	MCPTool         string `json:"mcp_tool"`
	Description     string `json:"description"`
	RecordsObserved int    `json:"records_observed"`
	Coverage        string `json:"coverage"`
}

// LayerCatalog is the offline list of supported layers.
type LayerCatalog struct {
	ObservedOn string      `json:"observed_on"`
	Layers     []LayerInfo `json:"layers"`
	Note       string      `json:"note"`
	Source     Source      `json:"source"`
}

// Layers returns the offline catalog. It performs no network I/O.
func (c *Client) Layers() *LayerCatalog {
	const designationCoverage = "Spain-wide list. Marine sites also list AGE, the central administration, as a region."
	return &LayerCatalog{
		ObservedOn: "2026-12-24",
		Layers: []LayerInfo{
			{forestLayer.name, "forests", "natura2000_search_forests", "Forest properties, including the public-utility catalogue (MUP).", 29840,
				"16,627 records are public-utility forests. Records exist only where the regional authority reported them."},
			{viaLayer.name, "vias", "natura2000_search_vias_pecuarias", "Drove roads (vías pecuarias) of the general network (RGVP), one record per road and municipality.", 33056,
				"37 of 50 provinces."},
			{plotLayer.name, "inventory", "natura2000_search_inventory", "Processed plots of the Fourth National Forest Inventory (IFN4).", 60606,
				"42 of 50 provinces: none of the eight Andalusian provinces. 1,942 plots have no coordinates and never match a point filter."},
			{wetlandLayer.name, "wetlands", "natura2000_search_wetlands", "Spanish Wetland Inventory (IEZH), one record per wetland or subunit.", 1425,
				"10 of 17 autonomous communities."},
			{designationLayers[0].layer.name, "designations --type ramsar", "natura2000_search_designations", "Ramsar wetlands of international importance.", 76, designationCoverage},
			{designationLayers[1].layer.name, "designations --type mab", "natura2000_search_designations", "UNESCO biosphere reserves (MAB).", 55, designationCoverage},
			{designationLayers[2].layer.name, "designations --type geopark", "natura2000_search_designations", "UNESCO global geoparks.", 18, designationCoverage},
		},
		Note:   "Record counts and coverage were observed on the date shown and may change. Red Natura 2000 and protected natural areas have their own commands: check, rn2000, enp, and site.",
		Source: makeSource(c.Loopback()),
	}
}

// Catalog is the offline layer list of the whole tool. The protected-area fields keep their
// original names and values; the forestry layers are an added object.
type Catalog struct {
	*iepnb.LayersResult
	Forestry *LayerCatalog `json:"forestry"`
}

// Catalog returns every supported layer. It performs no network I/O.
func (c *Client) Catalog() *Catalog {
	return &Catalog{LayersResult: c.wfs.ListLayers(), Forestry: c.Layers()}
}
