package forestry

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

var fixedNow = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

// Attribute objects copied from live responses.
const (
	forestProps = `{"id_propfor":"ES120UP13210029","cd_monte":"UPES1200044","monte":"M.U.P. Nº 044 \"SELLERCIO, LA CORRA Y OTROS\"","monte_ca":"449","elenco":" ","nombre_propiedad":"Montes Públicos Entidades Locales Demaniales Comunales","nombre_afeccion":"Montes catalogados de Utilidad Pública (M.U.P)","sup_mup":151.9469,"sup_carto":151.99081396957027,"fc_declar":"1862-12-30T23:00:00Z","list_nombres_nuts3":"Ávila,Segovia","titular":"AYUNTAMIENTO DE TEVERGA","es_mup":1,"cmup":44,"fc_resolu_mup":null,"doc_resolu_mup":null,"es_des":null,"es_amoj":null,"es_junta":null,"es_c_gfs":null,"nombre_c_gfs":null}`
	viaProps    = `{"id_cod_vp":"04091002801","nb_via":"CAÑADA REAL","nb_tipo_vp":"Cañada","nb_est_vp":"Deslindada","nb_rnvp":"NO pertenece a RNVP","id_canada":0,"nb_canada":"No Cañada","nm_long":5101.2,"ds_obs":" ","fc_clasif":" ","codigoine":"4091","nut2_nom":"Andalucía","pro_ine":4,"pro_n_ine":"Almería"}`
)

func featureJSON(l layer, n int, props string) string {
	_, name, _ := strings.Cut(l.name, ":")
	return fmt.Sprintf(`{"type":"Feature","id":"%s.%d","geometry":null,"properties":%s}`, name, n, props)
}

func collectionJSON(matched string, features ...string) string {
	return fmt.Sprintf(`{"type":"FeatureCollection","features":[%s],"totalFeatures":%s,"numberMatched":%s,"numberReturned":%d,"timeStamp":"2026-12-24T23:11:25.026Z","crs":null}`,
		strings.Join(features, ","), matched, matched, len(features))
}

// fakeWFS records every query and answers with a fixed handler.
type fakeWFS struct {
	*httptest.Server
	mu      sync.Mutex
	queries []url.Values
	headers []http.Header
}

func newFakeWFS(t *testing.T, handler http.HandlerFunc) *fakeWFS {
	t.Helper()
	f := &fakeWFS{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != WFSPath {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		f.mu.Lock()
		f.queries = append(f.queries, r.URL.Query())
		f.headers = append(f.headers, r.Header.Clone())
		f.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func replyWith(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

func (f *fakeWFS) client(opts ...iepnb.ClientOption) *Client {
	base := []iepnb.ClientOption{iepnb.WithBaseURL(f.URL), iepnb.WithRetryDelay(0), iepnb.WithNowFunc(func() time.Time { return fixedNow })}
	return New(iepnb.NewClient(append(base, opts...)...))
}

func (f *fakeWFS) hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

func (f *fakeWFS) lastCQL() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) == 0 {
		return ""
	}
	return f.queries[len(f.queries)-1].Get("cql_filter")
}
