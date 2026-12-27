package routes

import (
	"fmt"
	"os"
	"strings"
)

// DefaultServerAddr is the default listen address for the unified egot-server mTLS binary.
// Override at runtime via the -addr flag or EGOT_ADDR environment variable.
const DefaultServerAddr = "localhost:8443"

// ServerAddr returns the configured server address from EGOT_ADDR, or DefaultServerAddr if unset.
func ServerAddr() string {
	if env := strings.TrimSpace(os.Getenv("EGOT_ADDR")); env != "" {
		return env
	}
	return DefaultServerAddr
}

// activePaths defines the active URL path templates served by the unified egot-server
// binary. Keys use Go's {id1}/{id2}/... ServeMux pattern syntax matching the patterns
// registered in internal/egotserver.
var activePaths = map[string]struct{}{
	// Root Discovery & Core
	"/dcap": {},
	"/tm":   {},

	// EDevice
	"/edev":                                               {},
	"/edev/{id1}":                                         {},
	"/edev/{id1}/adev":                                    {},
	"/edev/{id1}/adev/{id2}":                              {},
	"/edev/{id1}/aggp":                                    {},
	"/edev/{id1}/cfg":                                     {},
	"/edev/{id1}/cfg/prcfg":                               {},
	"/edev/{id1}/cfg/prcfg/{id2}":                         {},
	"/edev/{id1}/di":                                      {},
	"/edev/{id1}/di/loc":                                  {},
	"/edev/{id1}/di/loc/{id2}":                            {},
	"/edev/{id1}/dstat":                                   {},
	"/edev/{id1}/fs":                                      {},
	"/edev/{id1}/fsa":                                     {},
	"/edev/{id1}/fsa/{id2}":                               {},
	"/edev/{id1}/lel":                                     {},
	"/edev/{id1}/lel/{id2}":                               {},
	"/edev/{id1}/lsl":                                     {},
	"/edev/{id1}/lsl/{id2}":                               {},
	"/edev/{id1}/ns":                                      {},
	"/edev/{id1}/ns/{id2}":                                {},
	"/edev/{id1}/ns/{id2}/addr":                           {},
	"/edev/{id1}/ns/{id2}/addr/{id3}":                     {},
	"/edev/{id1}/ns/{id2}/addr/{id3}/rpl":                 {},
	"/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}":           {},
	"/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}/srt":       {},
	"/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}/srt/{id5}": {},
	"/edev/{id1}/ns/{id2}/ll":                             {},
	"/edev/{id1}/ns/{id2}/ll/{id3}":                       {},
	"/edev/{id1}/ns/{id2}/ll/{id3}/nbh":                   {},
	"/edev/{id1}/ns/{id2}/ll/{id3}/nbh/{id4}":             {},
	"/edev/{id1}/prxy":                                    {},
	"/edev/{id1}/prxy/{id2}":                              {},
	"/edev/{id1}/ps":                                      {},
	"/edev/{id1}/rg":                                      {},
	"/edev/{id1}/sub":                                     {},
	"/edev/{id1}/sub/{id2}":                               {},

	// DER & DERP (unified under DER handler)
	"/der":                    {},
	"/der/{id1}":              {},
	"/der/{id1}/cdc":          {},
	"/der/{id1}/cdp":          {},
	"/der/{id1}/dera":         {},
	"/der/{id1}/dercap":       {},
	"/der/{id1}/dercom":       {},
	"/der/{id1}/dercom/{id2}": {},
	"/der/{id1}/derg":         {},
	"/der/{id1}/derp":         {},
	"/der/{id1}/ders":         {},
	"/der/{id1}/upt":          {},
	"/derp":                   {},
	"/derp/{id1}":             {},
	"/derp/{id1}/actderc":     {},
	"/derp/{id1}/dc":          {},
	"/derp/{id1}/dc/{id2}":    {},
	"/derp/{id1}/dderc":       {},
	"/derp/{id1}/derc":        {},
	"/derp/{id1}/derc/{id2}":  {},

	// DR
	"/dr":                 {},
	"/dr/{id1}":           {},
	"/dr/{id1}/actedc":    {},
	"/dr/{id1}/edc":       {},
	"/dr/{id1}/edc/{id2}": {},

	// FlowReservation
	"/frq":       {},
	"/frq/{id1}": {},
	"/frp":       {},
	"/frp/{id1}": {},

	// MUP
	"/mup":          {},
	"/mup/{id1}":    {},
	"/mup/{id1}/mr": {},

	// Notify
	"/ntfy":       {},
	"/ntfy/{id1}": {},

	// Rsps
	"/rsps":                 {},
	"/rsps/{id1}":           {},
	"/rsps/{id1}/rsp":       {},
	"/rsps/{id1}/rsp/{id2}": {},

	// TariffProfile
	"/tp":                                    {},
	"/tp/{id1}":                              {},
	"/tp/{id1}/rc":                           {},
	"/tp/{id1}/rc/{id2}":                     {},
	"/tp/{id1}/rc/{id2}/acttti":              {},
	"/tp/{id1}/rc/{id2}/tti":                 {},
	"/tp/{id1}/rc/{id2}/tti/{id3}":           {},
	"/tp/{id1}/rc/{id2}/tti/{id3}/cti":       {},
	"/tp/{id1}/rc/{id2}/tti/{id3}/cti/{id4}": {},

	// Bill
	"/bill":                          {},
	"/bill/{id1}":                    {},
	"/bill/{id1}/ca":                 {},
	"/bill/{id1}/ca/{id2}":           {},
	"/bill/{id1}/ca/{id2}/actbp":     {},
	"/bill/{id1}/ca/{id2}/bp":        {},
	"/bill/{id1}/ca/{id2}/bp/{id3}":  {},
	"/bill/{id1}/ca/{id2}/pro":       {},
	"/bill/{id1}/ca/{id2}/pro/{id3}": {},
	"/bill/{id1}/ca/{id2}/tar":       {},
	"/bill/{id1}/ca/{id2}/tar/{id3}": {},
	"/bill/{id1}/ca/{id2}/ver":       {},
	"/bill/{id1}/ca/{id2}/ver/{id3}": {},
	"/bill/{id1}/ss":                 {},

	// PPY
	"/ppy":                {},
	"/ppy/{id1}":          {},
	"/ppy/{id1}/ab":       {},
	"/ppy/{id1}/actsi":    {},
	"/ppy/{id1}/cr":       {},
	"/ppy/{id1}/cr/{id2}": {},
	"/ppy/{id1}/os":       {},
	"/ppy/{id1}/si":       {},
	"/ppy/{id1}/si/{id2}": {},

	// Operator orchestration
	"/operator":            {},
	"/operator/clock":      {},
	"/operator/schedule":   {},
	"/operator/dr":         {},
	"/operator/settlement": {},

	// Nested per-EndDevice aliases
	"/edev/{id1}/der": {},
	"/edev/{id1}/frq": {},
	"/edev/{id1}/frp": {},
}

// LinkFor returns the full https URL template for a registered active path
// pointing at the unified egot-server address.
func LinkFor(path string) string {
	return LinkForAddr(ServerAddr(), path)
}

// LinkForAddr returns the full https URL template for a registered active path
// using a custom host:port address.
func LinkForAddr(addr, path string) string {
	if _, ok := activePaths[path]; !ok {
		panic(fmt.Sprintf("routes: no service mapping for path %q", path))
	}
	return "https://" + addr + path
}

// IsRegistered reports whether path is part of the active egot-server route table.
func IsRegistered(path string) bool {
	_, ok := activePaths[path]
	return ok
}

// ActivePaths returns a copy of all active path templates registered by egot-server.
func ActivePaths() []string {
	paths := make([]string, 0, len(activePaths))
	for p := range activePaths {
		paths = append(paths, p)
	}
	return paths
}
