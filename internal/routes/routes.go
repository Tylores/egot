package routes

import "fmt"

const (
	// Server is the default listen address for the unified egot-server mTLS binary.
	Server = "localhost:8443"

	// Gateway is an alias for Server, preserved for existing client/crawler tooling.
	Gateway = Server

	// Service address constants aliased to the single egot-server address so
	// legacy microservice packages continue to compile without per-service port maps.
	BRS             = Server
	Bill            = Server
	DCAP            = Server
	DR              = Server
	EDevice         = Server
	File            = Server
	MUP             = Server
	Messaging       = Server
	Notify          = Server
	PPY             = Server
	SDevice         = Server
	TariffProfile   = Server
	TimeOfUse       = Server
	UPT             = Server
	DER             = Server
	FlowReservation = Server
	Operator        = Server
	Rsps            = Server
)

// serviceMap maps each active egot-server URL path template to the unified Server
// address. Keys use Go's {id1}/{id2}/... ServeMux pattern syntax matching both the
// WADL samplePath attributes and the patterns registered in internal/egotserver.
var serviceMap = map[string]string{
	// Root Discovery & Core
	"/dcap": Server,
	"/tm":   Server,

	// EDevice
	"/edev":                                               Server,
	"/edev/{id1}":                                         Server,
	"/edev/{id1}/adev":                                    Server,
	"/edev/{id1}/adev/{id2}":                              Server,
	"/edev/{id1}/aggp":                                    Server,
	"/edev/{id1}/cfg":                                     Server,
	"/edev/{id1}/cfg/prcfg":                               Server,
	"/edev/{id1}/cfg/prcfg/{id2}":                         Server,
	"/edev/{id1}/di":                                      Server,
	"/edev/{id1}/di/loc":                                  Server,
	"/edev/{id1}/di/loc/{id2}":                            Server,
	"/edev/{id1}/dstat":                                   Server,
	"/edev/{id1}/fs":                                      Server,
	"/edev/{id1}/fsa":                                     Server,
	"/edev/{id1}/fsa/{id2}":                               Server,
	"/edev/{id1}/lel":                                     Server,
	"/edev/{id1}/lel/{id2}":                               Server,
	"/edev/{id1}/lsl":                                     Server,
	"/edev/{id1}/lsl/{id2}":                               Server,
	"/edev/{id1}/ns":                                      Server,
	"/edev/{id1}/ns/{id2}":                                Server,
	"/edev/{id1}/ns/{id2}/addr":                           Server,
	"/edev/{id1}/ns/{id2}/addr/{id3}":                     Server,
	"/edev/{id1}/ns/{id2}/addr/{id3}/rpl":                 Server,
	"/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}":           Server,
	"/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}/srt":       Server,
	"/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}/srt/{id5}": Server,
	"/edev/{id1}/ns/{id2}/ll":                             Server,
	"/edev/{id1}/ns/{id2}/ll/{id3}":                       Server,
	"/edev/{id1}/ns/{id2}/ll/{id3}/nbh":                   Server,
	"/edev/{id1}/ns/{id2}/ll/{id3}/nbh/{id4}":             Server,
	"/edev/{id1}/prxy":                                    Server,
	"/edev/{id1}/prxy/{id2}":                              Server,
	"/edev/{id1}/ps":                                      Server,
	"/edev/{id1}/rg":                                      Server,
	"/edev/{id1}/sub":                                     Server,
	"/edev/{id1}/sub/{id2}":                               Server,

	// DER & DERP (unified under DER handler)
	"/der":                    Server,
	"/der/{id1}":              Server,
	"/der/{id1}/cdc":          Server,
	"/der/{id1}/cdp":          Server,
	"/der/{id1}/dera":         Server,
	"/der/{id1}/dercap":       Server,
	"/der/{id1}/dercom":       Server,
	"/der/{id1}/dercom/{id2}": Server,
	"/der/{id1}/derg":         Server,
	"/der/{id1}/derp":         Server,
	"/der/{id1}/ders":         Server,
	"/der/{id1}/upt":          Server,
	"/derp":                   Server,
	"/derp/{id1}":             Server,
	"/derp/{id1}/actderc":     Server,
	"/derp/{id1}/dc":          Server,
	"/derp/{id1}/dc/{id2}":    Server,
	"/derp/{id1}/dderc":       Server,
	"/derp/{id1}/derc":        Server,
	"/derp/{id1}/derc/{id2}":  Server,

	// DR
	"/dr":                 Server,
	"/dr/{id1}":           Server,
	"/dr/{id1}/actedc":    Server,
	"/dr/{id1}/edc":       Server,
	"/dr/{id1}/edc/{id2}": Server,

	// FlowReservation
	"/frq":       Server,
	"/frq/{id1}": Server,
	"/frp":       Server,
	"/frp/{id1}": Server,

	// MUP
	"/mup":          Server,
	"/mup/{id1}":    Server,
	"/mup/{id1}/mr": Server,

	// Notify
	"/ntfy":       Server,
	"/ntfy/{id1}": Server,

	// Rsps
	"/rsps":                 Server,
	"/rsps/{id1}":           Server,
	"/rsps/{id1}/rsp":       Server,
	"/rsps/{id1}/rsp/{id2}": Server,

	// TariffProfile
	"/tp":                                    Server,
	"/tp/{id1}":                              Server,
	"/tp/{id1}/rc":                           Server,
	"/tp/{id1}/rc/{id2}":                     Server,
	"/tp/{id1}/rc/{id2}/acttti":              Server,
	"/tp/{id1}/rc/{id2}/tti":                 Server,
	"/tp/{id1}/rc/{id2}/tti/{id3}":           Server,
	"/tp/{id1}/rc/{id2}/tti/{id3}/cti":       Server,
	"/tp/{id1}/rc/{id2}/tti/{id3}/cti/{id4}": Server,

	// Bill
	"/bill":                          Server,
	"/bill/{id1}":                    Server,
	"/bill/{id1}/ca":                 Server,
	"/bill/{id1}/ca/{id2}":           Server,
	"/bill/{id1}/ca/{id2}/actbp":     Server,
	"/bill/{id1}/ca/{id2}/bp":        Server,
	"/bill/{id1}/ca/{id2}/bp/{id3}":  Server,
	"/bill/{id1}/ca/{id2}/pro":       Server,
	"/bill/{id1}/ca/{id2}/pro/{id3}": Server,
	"/bill/{id1}/ca/{id2}/tar":       Server,
	"/bill/{id1}/ca/{id2}/tar/{id3}": Server,
	"/bill/{id1}/ca/{id2}/ver":       Server,
	"/bill/{id1}/ca/{id2}/ver/{id3}": Server,
	"/bill/{id1}/ss":                 Server,

	// PPY
	"/ppy":                Server,
	"/ppy/{id1}":          Server,
	"/ppy/{id1}/ab":       Server,
	"/ppy/{id1}/actsi":    Server,
	"/ppy/{id1}/cr":       Server,
	"/ppy/{id1}/cr/{id2}": Server,
	"/ppy/{id1}/os":       Server,
	"/ppy/{id1}/si":       Server,
	"/ppy/{id1}/si/{id2}": Server,

	// Operator orchestration
	"/operator":            Server,
	"/operator/clock":      Server,
	"/operator/schedule":   Server,
	"/operator/dr":         Server,
	"/operator/settlement": Server,

	// Nested per-EndDevice aliases
	"/edev/{id1}/der": Server,
	"/edev/{id1}/frq": Server,
	"/edev/{id1}/frp": Server,
}

// LinkFor returns the full https URL template for a registered active path
// pointing at the unified egot-server address.
func LinkFor(path string) string {
	return LinkForAddr(Server, path)
}

// LinkForAddr returns the full https URL template for a registered active path
// using a custom host:port address.
func LinkForAddr(addr, path string) string {
	if _, ok := serviceMap[path]; !ok {
		panic(fmt.Sprintf("routes: no service mapping for path %q", path))
	}
	return "https://" + addr + path
}

// IsRegistered reports whether path is part of the active egot-server route table.
func IsRegistered(path string) bool {
	_, ok := serviceMap[path]
	return ok
}

// ActivePaths returns a copy of all active path templates registered by egot-server.
func ActivePaths() []string {
	paths := make([]string, 0, len(serviceMap))
	for p := range serviceMap {
		paths = append(paths, p)
	}
	return paths
}
