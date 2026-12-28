package forestry

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

// TestLive checks the real service. It only requests small attribute pages.
func TestLiveForestry(t *testing.T) {
	if os.Getenv("NATURA2000_LIVE") != "1" {
		t.Skip("set NATURA2000_LIVE=1 to query iepnb.gob.es")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := New(iepnb.NewClient())
	two := Page{Limit: 2}

	t.Run("forests", func(t *testing.T) {
		accented, err := c.Forests(ctx, ForestQuery{Page: two, Owner: "Rascafría", Province: "Madrid", PublicUtility: true})
		if err != nil {
			t.Fatal(err)
		}
		plain, err := c.Forests(ctx, ForestQuery{Page: two, Owner: "rascafria", Province: "28", PublicUtility: true})
		if err != nil {
			t.Fatal(err)
		}
		if *accented.NumberMatched == 0 || *accented.NumberMatched != *plain.NumberMatched {
			t.Errorf("accent folding differs: %d and %d", *accented.NumberMatched, *plain.NumberMatched)
		}
		first := accented.Records[0]
		if first.PublicUtility == nil || !*first.PublicUtility || !strings.Contains(first.Owner, "RASCAFR") {
			t.Errorf("record = %+v", first)
		}
		byCode, err := c.Forests(ctx, ForestQuery{Page: Page{Code: first.Code}})
		if err != nil || byCode.Records[0].PropertyID != first.PropertyID {
			t.Errorf("code lookup = %+v, %v", byCode, err)
		}
	})
	t.Run("forests near a point", func(t *testing.T) {
		res, err := c.Forests(ctx, ForestQuery{Page: Page{Limit: 2, Near: &Near{Lat: 40.8, Lon: -4, RadiusM: 5000}}})
		if err != nil || *res.NumberMatched == 0 {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
	})
	t.Run("vias in a municipality stored without its zero", func(t *testing.T) {
		res, err := c.Vias(ctx, ViaQuery{Page: two, Municipality: "04091", Type: "canada"})
		if err != nil || *res.NumberMatched == 0 || res.Records[0].MunicipalityCode != "04091" {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
	})
	t.Run("every via type and status exists", func(t *testing.T) {
		for _, v := range ViaTypeValues() {
			if res, err := c.Vias(ctx, ViaQuery{Page: Page{Limit: 1}, Type: v}); err != nil || *res.NumberMatched == 0 {
				t.Errorf("type %s: %v", v, err)
			}
		}
		for _, v := range ViaStatusValues() {
			if res, err := c.Vias(ctx, ViaQuery{Page: Page{Limit: 1}, Status: v}); err != nil || *res.NumberMatched == 0 {
				t.Errorf("status %s: %v", v, err)
			}
		}
	})
	t.Run("wetlands", func(t *testing.T) {
		res, err := c.Wetlands(ctx, WetlandQuery{Page: two, Region: "Andalucía", Name: "dulce"})
		if err != nil || *res.NumberMatched == 0 || res.Records[0].AreaHa == nil {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
	})
	t.Run("designations", func(t *testing.T) {
		quoted, err := c.Designations(ctx, DesignationQuery{Page: two, Type: "ramsar", Name: "L'Albufera"})
		if err != nil || *quoted.NumberMatched != 1 {
			t.Fatalf("quoted name: %+v, %v", quoted, err)
		}
		sum := 0
		for _, kind := range DesignationTypeValues() {
			res, err := c.Designations(ctx, DesignationQuery{Page: Page{Limit: 1}, Type: kind})
			if err != nil || res.NumberReturned != 1 {
				t.Fatalf("%s: %+v, %v", kind, res, err)
			}
			sum += *res.NumberMatched
		}
		all, err := c.Designations(ctx, DesignationQuery{Page: Page{Limit: 1, Offset: sum - 1}})
		if err != nil || *all.NumberMatched != sum || all.NumberReturned != 1 || all.Records[0].Type != "geopark" || *all.Truncated {
			t.Fatalf("combined paging: %+v, %v", all, err)
		}
	})
	t.Run("inventory", func(t *testing.T) {
		res, err := c.Inventory(ctx, InventoryQuery{Page: two, Province: "Madrid", Species: "21"})
		if err != nil || *res.NumberMatched == 0 {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
		p := res.Records[0]
		if p.Lat == nil || *p.Lat < 40 || *p.Lat > 42 || p.BiomassTHa == nil {
			t.Errorf("plot = %+v", p)
		}
		if one, err := c.Inventory(ctx, InventoryQuery{Page: Page{Code: p.Code}}); err != nil || *one.NumberMatched != 1 {
			t.Errorf("plot code %s is not unique: %v", p.Code, err)
		}
	})
	t.Run("names with ordinals, line breaks, and double spaces", func(t *testing.T) {
		for name, want := range map[string]int{
			"M.U.P. Nº 103": 1, "SUASAGRAS": 1, "CASTELO GRANDE E  PEDREGAL E BOLANTÓN": 1, "L´ARTOSA": 1, "nº": 0, "Sª": 0, // 0 means any positive total
		} {
			res, err := c.Forests(ctx, ForestQuery{Page: two, Name: name})
			if err != nil {
				t.Errorf("%q: %v", name, err)
				continue
			}
			t.Logf("%q matched %d", name, *res.NumberMatched)
			if *res.NumberMatched == 0 || (want > 0 && *res.NumberMatched != want) {
				t.Errorf("%q matched %d, want %d (0 means any)", name, *res.NumberMatched, want)
			}
		}
		if res, err := c.Vias(ctx, ViaQuery{Page: two, Name: "COLADA Nº 1"}); err != nil || *res.NumberMatched == 0 {
			t.Errorf("drove road: %+v, %v", res, err)
		}
	})
	t.Run("53xxx municipality", func(t *testing.T) {
		res, err := c.Vias(ctx, ViaQuery{Page: two, Municipality: "53073"})
		if err != nil || *res.NumberMatched == 0 || res.Records[0].MunicipalityCode != "53073" {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
		both, err := c.Vias(ctx, ViaQuery{Page: two, Municipality: "53073", Province: res.Records[0].ProvinceCode})
		if err != nil || *both.NumberMatched == 0 {
			t.Errorf("with its province: %+v, %v", both, err)
		}
	})
	t.Run("islands", func(t *testing.T) {
		for _, island := range []string{"Tenerife", "Gran Canaria", "Mallorca"} {
			res, err := c.Forests(ctx, ForestQuery{Page: two, Province: island})
			if err != nil || *res.NumberMatched == 0 || !strings.Contains(strings.Join(res.Records[0].Provinces, ","), island) {
				t.Errorf("%s: %+v, %v", island, res, err)
			}
		}
	})
	t.Run("placeholder zeros", func(t *testing.T) {
		trees, err := c.Inventory(ctx, InventoryQuery{Page: Page{Code: "05-0173-1-1"}})
		if err != nil {
			t.Fatal(err)
		}
		if p := trees.Records[0]; p.TreesPerHa == nil || *p.TreesPerHa <= 0 || p.MeanDiameterMM != nil || p.DominantHeightM == nil {
			t.Errorf("plot with trees = %+v", p)
		}
		treeless, err := c.Inventory(ctx, InventoryQuery{Page: Page{Code: "33-0851-2-4"}})
		if err != nil {
			t.Fatal(err)
		}
		if p := treeless.Records[0]; p.FuelModel != nil || p.TreesPerHa == nil || *p.TreesPerHa != 0 || p.MeanDiameterMM == nil {
			t.Errorf("treeless plot = %+v", p)
		}
	})
}
