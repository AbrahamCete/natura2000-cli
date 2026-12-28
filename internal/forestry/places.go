package forestry

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/AbrahamCete/natura2000-cli/internal/safe"
)

// province maps one INE province to the names each layer uses. The forest layer lists NUTS 3
// names, which split the Balearic and Canary provinces into islands.
type province struct {
	code        string
	name        string
	aliases     []string
	forestNames []string // defaults to name
	island      string   // set by lookupProvince when the input named one island
}

var provinces = []province{
	{code: "01", name: "Álava", aliases: []string{"Araba"}, forestNames: []string{"Araba/Álava"}},
	{code: "02", name: "Albacete"},
	{code: "03", name: "Alicante", aliases: []string{"Alacant"}},
	{code: "04", name: "Almería"},
	{code: "05", name: "Ávila"},
	{code: "06", name: "Badajoz"},
	{code: "07", name: "Illes Balears", aliases: []string{"Baleares", "Islas Baleares", "Balears"}, forestNames: []string{"Mallorca", "Menorca", "Ibiza y Formentera"}},
	{code: "08", name: "Barcelona"},
	{code: "09", name: "Burgos"},
	{code: "10", name: "Cáceres"},
	{code: "11", name: "Cádiz"},
	{code: "12", name: "Castellón", aliases: []string{"Castelló"}},
	{code: "13", name: "Ciudad Real"},
	{code: "14", name: "Córdoba"},
	{code: "15", name: "A Coruña", aliases: []string{"La Coruña", "Coruña"}},
	{code: "16", name: "Cuenca"},
	{code: "17", name: "Girona", aliases: []string{"Gerona"}},
	{code: "18", name: "Granada"},
	{code: "19", name: "Guadalajara"},
	{code: "20", name: "Gipuzkoa", aliases: []string{"Guipúzcoa"}},
	{code: "21", name: "Huelva"},
	{code: "22", name: "Huesca"},
	{code: "23", name: "Jaén"},
	{code: "24", name: "León"},
	{code: "25", name: "Lleida", aliases: []string{"Lérida"}},
	{code: "26", name: "La Rioja", aliases: []string{"Rioja"}},
	{code: "27", name: "Lugo"},
	{code: "28", name: "Madrid", aliases: []string{"Comunidad de Madrid"}},
	{code: "29", name: "Málaga"},
	{code: "30", name: "Murcia", aliases: []string{"Región de Murcia"}},
	{code: "31", name: "Navarra", aliases: []string{"Nafarroa", "Comunidad Foral de Navarra"}},
	{code: "32", name: "Ourense", aliases: []string{"Orense"}},
	{code: "33", name: "Asturias", aliases: []string{"Principado de Asturias"}},
	{code: "34", name: "Palencia"},
	{code: "35", name: "Las Palmas", forestNames: []string{"Gran Canaria", "Fuerteventura", "Lanzarote"}},
	{code: "36", name: "Pontevedra"},
	{code: "37", name: "Salamanca"},
	{code: "38", name: "Santa Cruz de Tenerife", forestNames: []string{"Tenerife", "La Palma", "La Gomera", "El Hierro"}},
	{code: "39", name: "Cantabria"},
	{code: "40", name: "Segovia"},
	{code: "41", name: "Sevilla"},
	{code: "42", name: "Soria"},
	{code: "43", name: "Tarragona"},
	{code: "44", name: "Teruel"},
	{code: "45", name: "Toledo"},
	{code: "46", name: "Valencia", aliases: []string{"València"}},
	{code: "47", name: "Valladolid"},
	{code: "48", name: "Bizkaia", aliases: []string{"Vizcaya"}},
	{code: "49", name: "Zamora"},
	{code: "50", name: "Zaragoza"},
	{code: "51", name: "Ceuta"},
	{code: "52", name: "Melilla"},
}

func (p province) namesInForestLayer() []string {
	if len(p.forestNames) > 0 {
		return p.forestNames
	}
	return []string{p.name}
}

// region maps an autonomous community to the numeric NUTS 2 code used by the wetland and
// designation layers.
type region struct {
	code    string
	name    string
	aliases []string
}

var regions = []region{
	{"11", "Galicia", nil},
	{"12", "Asturias", []string{"Principado de Asturias"}},
	{"13", "Cantabria", nil},
	{"21", "País Vasco", []string{"Euskadi"}},
	{"22", "Navarra", []string{"Comunidad Foral de Navarra"}},
	{"23", "La Rioja", []string{"Rioja"}},
	{"24", "Aragón", nil},
	{"30", "Madrid", []string{"Comunidad de Madrid"}},
	{"41", "Castilla y León", nil},
	{"42", "Castilla-La Mancha", []string{"Castilla La Mancha", "Castilla - La Mancha"}},
	{"43", "Extremadura", nil},
	{"51", "Cataluña", []string{"Catalunya"}},
	{"52", "Comunitat Valenciana", []string{"Comunidad Valenciana", "Valencia", "València"}},
	{"53", "Illes Balears", []string{"Baleares", "Islas Baleares", "Balears"}},
	{"61", "Andalucía", nil},
	{"62", "Murcia", []string{"Región de Murcia"}},
	{"63", "Ceuta", nil},
	{"64", "Melilla", nil},
	{"70", "Canarias", []string{"Islas Canarias"}},
}

func regionName(code string) string {
	for _, r := range regions {
		if r.code == code {
			return r.name
		}
	}
	return ""
}

// placeForms splits a bilingual name such as "Alicante/Alacant" and puts the article of each
// inverted INE form first, so "Coruña, A" becomes "a coruna".
func placeForms(raw string) []string {
	forms := strings.Split(raw, "/")
	for i, form := range forms {
		if name, article, ok := strings.Cut(form, ","); ok && strings.TrimSpace(name) != "" && strings.TrimSpace(article) != "" {
			form = article + " " + name
		}
		forms[i] = foldName(form)
	}
	return forms
}

// matchesPlace requires every form to name the same place, so "Madrid/Toledo" matches none.
func matchesPlace(forms []string, names ...string) bool {
	for _, form := range forms {
		if !slices.ContainsFunc(names, func(name string) bool { return form == foldName(name) }) {
			return false
		}
	}
	return true
}

// lookupProvince also accepts the island names that the forest layer lists as provinces. For an
// island it returns the INE province with island set and forestNames narrowed to that island.
func lookupProvince(raw string) (province, error) {
	if err := checkPlaceInput(raw, "province"); err != nil {
		return province{}, err
	}
	forms := placeForms(raw)
	for _, p := range provinces {
		if matchesPlace(forms, append([]string{p.code, p.name}, p.aliases...)...) {
			return p, nil
		}
		for _, island := range p.forestNames {
			if len(p.forestNames) > 1 && matchesPlace(forms, island) {
				p.island, p.forestNames = island, []string{island}
				return p, nil
			}
		}
	}
	return province{}, &ValidationError{Message: fmt.Sprintf("unknown province %s (use a Spanish province name or a two-digit INE code from 01 to 52)", safe.QuoteInput(raw))}
}

func lookupRegion(raw string) (region, error) {
	if err := checkPlaceInput(raw, "region"); err != nil {
		return region{}, err
	}
	forms := placeForms(raw)
	for _, r := range regions {
		if matchesPlace(forms, append([]string{r.name}, r.aliases...)...) {
			return r, nil
		}
	}
	return region{}, &ValidationError{Message: fmt.Sprintf("unknown region %s (use the name of a Spanish autonomous community)", safe.QuoteInput(raw))}
}

func checkPlaceInput(raw, field string) error {
	if safe.HasInvalidInput(raw) {
		return &ValidationError{Message: field + " contains invalid UTF-8, control, or invisible characters"}
	}
	if safe.IsEffectivelyEmpty(raw) {
		return &ValidationError{Message: field + " must not be empty"}
	}
	return nil
}

// foldName lowercases, strips Latin accents, and collapses spaces for local comparisons.
func foldName(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(stripAccents(s)), " "))
}

// accentGroups lists each base character followed by its variants. It mirrors the upstream
// strStripAccents function, which is a compatibility decomposition (NFKD) minus combining
// marks, for the characters found in Spanish, Catalan, Galician, Basque, Portuguese, and French
// names. NFKD also turns "º" into "o", "ª" into "a", and the spacing acute "´" into a space.
var accentGroups = []string{
	" ´", "AÀÁÂÃÄÅĀĂĄ", "aàáâãäåāăąª", "CÇĆČ", "cçćč", "EÈÉÊËĒĖĘĚ", "eèéêëēėęě",
	"IÌÍÎÏĪĬĮ", "iìíîïīĭį", "NÑŃŇ", "nñńň", "OÒÓÔÕÖŌŎŐ", "oòóôõöōŏőº",
	"UÙÚÛÜŪŬŮŰ", "uùúûüūŭůű", "YÝŸ", "yýÿ", "SŚŞŠ", "sśşš", "ZŹŻŽ", "zźżž",
}

var accentFold = func() map[rune]rune {
	m := make(map[rune]rune)
	for _, group := range accentGroups {
		runes := []rune(group)
		for _, r := range runes[1:] {
			m[r] = runes[0]
		}
	}
	return m
}()

func stripAccents(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		if base, ok := accentFold[r]; ok {
			return base
		}
		return r
	}, s)
}
