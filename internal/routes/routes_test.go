package routes_test

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/Tylores/egot/internal/egotserver"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/routes"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func TestLinksAndMuxParity(t *testing.T) {
	if got := routes.LinkForAddr(":8443", "/dcap"); got != "https://localhost:8443/dcap" {
		t.Fatal(got)
	}
	if routes.LinkFor("/unknown") != "" || routes.IsRegistered("/operator") {
		t.Fatal("unknown or admin route registered")
	}
	repo := store.New(":memory:")
	if err := repo.Load(); err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	reg := registry.NewWithDB(repo.DB(), repo.ReadDB())
	if err := reg.Load(); err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	leaf := &x509.Certificate{Raw: []byte("route test")}
	lfdi := sep.ComputeLFDI(leaf.Raw)
	sfdi, err := sep.ToSFDI(lfdi)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprint(sfdi)
	if err := reg.RegisterLFDI(lfdi, id, "test"); err != nil {
		t.Fatal(err)
	}
	mux, _, err := egotserver.NewMux(repo, reg)
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`\{id[0-9]+\}`)
	for _, route := range routes.ActivePaths() {
		// A registered path rejects the unknown method with 501, an
		// unmatched path hits the mux's 404 fallback.
		r := httptest.NewRequest("UNKNOWN", pattern.ReplaceAllString(route, id), nil)
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != 501 {
			t.Errorf("%s: %d", route, w.Code)
		}
	}
}
