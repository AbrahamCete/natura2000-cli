package forestry

import "testing"

func TestProvinceNameForms(t *testing.T) {
	tests := map[string]string{ // input to INE code
		"Coruña, A": "15", "Coruña, La": "15", "coruna , a": "15", "Rioja, La": "26", "Palmas, Las": "35", "Balears, Illes": "07",
		"Asturias, Principado de": "33", "Principado de Asturias": "33",
		"Madrid, Comunidad de": "28", "Murcia, Región de": "30", "Navarra, Comunidad Foral de": "31",
		"Alicante/Alacant": "03", "Alacant / Alicante": "03", "Castellón/Castelló": "12", "Valencia/València": "46",
		"Araba/Álava": "01", "Álava/Araba": "01",
		"Tenerife": "38", "La Palma": "38", "Palma, La": "38", "Gomera, La": "38", "El Hierro": "38",
		"Gran Canaria": "35", "Fuerteventura": "35", "Lanzarote": "35", "Mallorca": "07", "Menorca": "07", "Ibiza y Formentera": "07",
		"Las Palmas": "35", "Santa Cruz de Tenerife": "38", "15": "15", "Madrid": "28",
	}
	for in, want := range tests {
		if p, err := lookupProvince(in); err != nil || p.code != want {
			t.Errorf("%q = %s, %v; want %s", in, p.code, err, want)
		}
	}
	for _, in := range []string{"Madrid/Toledo", "Madrid/", "/Madrid", "/", ",", "Madrid,", ", Madrid", "A, B, C", "Madrid/Lisboa", "Coruña, Las"} {
		if p, err := lookupProvince(in); err == nil {
			t.Errorf("%q was accepted as %s", in, p.name)
		}
	}
}

func TestRegionNameForms(t *testing.T) {
	tests := map[string]string{
		"Rioja, La": "23", "Balears, Illes": "53", "Asturias, Principado de": "12", "Madrid, Comunidad de": "30",
		"Murcia, Región de": "62", "Navarra, Comunidad Foral de": "22", "Cataluña/Catalunya": "51", "País Vasco/Euskadi": "21",
		"Valencia/València": "52", "Castilla - La Mancha": "42", "Aragón": "24",
	}
	for in, want := range tests {
		if r, err := lookupRegion(in); err != nil || r.code != want {
			t.Errorf("%q = %s, %v; want %s", in, r.code, err, want)
		}
	}
	if r, err := lookupRegion("Galicia/Aragón"); err == nil {
		t.Errorf("two regions were accepted as %s", r.name)
	}
}
