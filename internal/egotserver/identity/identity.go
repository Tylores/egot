// Package identity authenticates SEP requests and carries the verified device
// identity from the server to function-set handlers.
package identity

import (
	"context"
	"net/http"

	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/sep"
)

type Device struct {
	LFDI string
	SFDI sep.SFDIType
}

type contextKey struct{}

// From returns the device for a request dispatched by Authenticate.
func From(r *http.Request) Device {
	return r.Context().Value(contextKey{}).(Device)
}

// Authenticate accepts only registered leaf certificates verified by the TLS server.
func Authenticate(reg *registry.Registry, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			sep.WriteError(w, http.StatusUnauthorized, 0)
			return
		}
		leaf := r.TLS.VerifiedChains[0][0]
		if leaf == nil || len(leaf.Raw) == 0 {
			sep.WriteError(w, http.StatusUnauthorized, 0)
			return
		}
		lfdi := sep.ComputeLFDI(leaf.Raw)
		if !reg.IsAuthorized(lfdi) {
			sep.WriteError(w, http.StatusForbidden, 0)
			return
		}
		sfdi, err := sep.ToSFDI(lfdi)
		if err != nil {
			sep.WriteError(w, http.StatusUnauthorized, 0)
			return
		}
		ctx := context.WithValue(r.Context(), contextKey{}, Device{LFDI: lfdi, SFDI: sfdi})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
