// Package egotserver wires the SEP mTLS and loopback operator listeners
// to a shared store and simulated clock.
package egotserver

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	billHandler "github.com/Tylores/egot/internal/Bill/handler"
	dcapHandler "github.com/Tylores/egot/internal/DCAP/handler"
	derHandler "github.com/Tylores/egot/internal/DER/handler"
	drHandler "github.com/Tylores/egot/internal/DR/handler"
	edevHandler "github.com/Tylores/egot/internal/EDevice/handler"
	frHandler "github.com/Tylores/egot/internal/FlowReservation/handler"
	mupHandler "github.com/Tylores/egot/internal/MUP/handler"
	ntfyHandler "github.com/Tylores/egot/internal/Notify/handler"
	ppyHandler "github.com/Tylores/egot/internal/PPY/handler"
	tpHandler "github.com/Tylores/egot/internal/TariffProfile/handler"
	tmHandler "github.com/Tylores/egot/internal/TimeOfUse/handler"
	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/operator"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/routes"
	rspsHandler "github.com/Tylores/egot/internal/rsps/handler"
	"github.com/Tylores/egot/internal/simclock"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/internal/tlsutil"
	"github.com/Tylores/egot/sep"
)

// DefaultServerAddr is the default mTLS listen address for egot-server.
const DefaultServerAddr = routes.DefaultServerAddr

// Config holds runtime configuration for the unified egot-server.
type Config struct {
	Addr     string
	UIAddr   string
	DBPath   string
	SSLDir   string
	CertFile string
	KeyFile  string
}

// DefaultConfig returns sensible defaults for running egot-server locally.
// EGOT_ADDR overrides the default mTLS listen address when set.
func DefaultConfig() Config {
	return Config{
		Addr:     routes.ServerAddr(),
		UIAddr:   "127.0.0.1:8080",
		DBPath:   "data/egot.db",
		SSLDir:   "./ssl",
		CertFile: "./ssl/server.crt",
		KeyFile:  "./ssl/server.key",
	}
}

// NewMux builds the authenticated SEP handler. The operator service shares its
// clock but is mounted separately, only by NewAdminHandler.
func NewMux(repo *store.Store, reg *registry.Registry) (http.Handler, *operator.Service, error) {
	dcap, err := dcapHandler.NewHandler()
	if err != nil {
		return nil, nil, fmt.Errorf("marshal device capability: %w", err)
	}
	mux := http.NewServeMux()
	clock := simclock.New()

	tmH := tmHandler.NewHandler()
	tmH.SetClock(clock)
	derH := derHandler.NewHandler(repo)
	frH := frHandler.NewHandler(repo)

	registerMethods(mux, "/dcap", dcap.GETDeviceCapability, nil, nil, nil)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { sep.WriteError(w, http.StatusNotFound, 0) })
	registerTimeOfUse(mux, tmH)
	registerEDevice(mux, edevHandler.NewHandler(repo))
	registerDER(mux, derH)
	registerDR(mux, drHandler.NewHandler(repo))
	registerFlowReservation(mux, frH)
	registerMUP(mux, mupHandler.NewHandler(repo))
	registerNotify(mux, ntfyHandler.NewHandler(repo))
	registerRsps(mux, rspsHandler.NewHandler(repo))
	registerTariffProfile(mux, tpHandler.NewHandler(repo))
	registerBill(mux, billHandler.NewHandler(repo))
	registerPPY(mux, ppyHandler.NewHandler(repo))

	// Nested IEEE 2030.5 per-EndDevice aliases (/edev/{id1}/der, /frq, /frp)
	// delegating directly to the unified DER and FlowReservation handlers.
	registerMethods(mux, "/edev/{id1}/der", derH.GETDERList, derH.POSTDERList, nil, nil)
	registerMethods(mux, "/edev/{id1}/frq", frH.GETFlowReservationRequestList, frH.POSTFlowReservationRequestList, nil, nil)
	registerMethods(mux, "/edev/{id1}/frp", frH.GETFlowReservationResponseList, frH.POSTFlowReservationResponseList, nil, nil)

	opSvc := operator.NewService(repo, reg)
	opSvc.SetClock(clock)
	authenticated := identity.Authenticate(reg, limitBody(mux))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w = headWriter{w}
		}
		authenticated.ServeHTTP(w, r)
	}), opSvc, nil
}

// NewHTTPServer creates an mTLS-configured *http.Server serving mux using
// standard TLS 1.2+ cipher suites (without Nginx header forwarding).
func NewHTTPServer(addr, sslDir string, handler http.Handler) (*http.Server, error) {
	tlsCfg, err := tlsutil.NewServerConfig(sslDir)
	if err != nil {
		return nil, fmt.Errorf("tls config: %w", err)
	}
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}, nil
}

// NewAdminHandler serves the operator API and optionally the Workbench UI.
// Check the socket peer even when the listener is bound to a loopback address.
func NewAdminHandler(op *operator.Service, ui http.Handler, observe func(http.Handler) http.Handler) http.Handler {
	ops := http.NewServeMux()
	op.RegisterRoutes(ops)
	mux := http.NewServeMux()
	// Record operator traffic separately so the UI event streams retain
	// their native http.Flusher and do not record themselves.
	api := limitBody(ops)
	if observe != nil {
		api = observe(api)
	}
	mux.Handle("/operator/", api)
	if ui != nil {
		mux.Handle("/", ui)
	}
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			sep.WriteError(w, http.StatusForbidden, 0)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func limitBody(next http.Handler) http.Handler {
	const maxBytes = 4 << 20
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBytes {
			sep.WriteError(w, http.StatusRequestEntityTooLarge, 0)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		// A streaming decoder may accept the first object before reaching the
		// limit. Check unknown-length bodies before dispatching a mutation.
		if r.ContentLength < 0 {
			body, err := io.ReadAll(r.Body)
			if _, ok := err.(*http.MaxBytesError); ok {
				sep.WriteError(w, http.StatusRequestEntityTooLarge, 0)
				return
			}
			if err != nil {
				sep.WriteError(w, http.StatusBadRequest, 0)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next.ServeHTTP(w, r)
	})
}

// HEAD follows GET, including its validation and headers, without a payload.
type headWriter struct{ http.ResponseWriter }

func (headWriter) Write(data []byte) (int, error) { return len(data), nil }

// Dispatch after ServeMux decodes the path variables so ownership checks
// also cover aliases and methods the resource does not implement.
func registerMethods(mux *http.ServeMux, path string, get, post, put, del http.HandlerFunc) {
	owned := strings.HasPrefix(path, "/edev/{id1}") || strings.HasPrefix(path, "/bill/{id1}") || strings.HasPrefix(path, "/ppy/{id1}")
	methods := map[string]http.HandlerFunc{"GET": get, "HEAD": get, "POST": post, "PUT": put, "DELETE": del}
	var allow []string
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "DELETE"} {
		if methods[method] != nil {
			allow = append(allow, method)
		}
	}
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		if owned && r.PathValue("id1") != strconv.FormatUint(uint64(identity.From(r).SFDI), 10) {
			sep.WriteError(w, http.StatusForbidden, 0)
			return
		}
		handler, known := methods[r.Method]
		if !known || len(allow) == 0 || (handler == nil && (r.Method == http.MethodGet || r.Method == http.MethodHead)) {
			sep.WriteError(w, http.StatusNotImplemented, 0)
			return
		}
		if handler == nil {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			sep.WriteError(w, http.StatusMethodNotAllowed, 0)
			return
		}
		handler(w, r)
	})
}

func registerTimeOfUse(mux *http.ServeMux, h *tmHandler.Handler) {
	registerMethods(mux, "/tm", h.GETTime, nil, nil, nil)
}

func registerEDevice(mux *http.ServeMux, h *edevHandler.Handler) {
	registerMethods(mux, "/edev", h.GETEndDeviceList, h.POSTEndDeviceList, nil, nil)
	registerMethods(mux, "/edev/{id1}", h.GETEndDevice, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/rg", h.GETRegistration, h.POSTRegistration, nil, nil)
	registerMethods(mux, "/edev/{id1}/dstat", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/prxy", nil, h.POSTProxiedDeviceList, nil, nil)
	registerMethods(mux, "/edev/{id1}/prxy/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/aggp", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/adev", nil, h.POSTAggregatedDeviceList, nil, nil)
	registerMethods(mux, "/edev/{id1}/adev/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/fsa", nil, h.POSTFunctionSetAssignmentsList, nil, nil)
	registerMethods(mux, "/edev/{id1}/fsa/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/sub", nil, h.POSTSubscriptionList, nil, nil)
	registerMethods(mux, "/edev/{id1}/sub/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/di", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/di/loc", nil, h.POSTSupportedLocaleList, nil, nil)
	registerMethods(mux, "/edev/{id1}/di/loc/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/ps", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns", nil, h.POSTIPInterfaceList, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr", nil, h.POSTIPAddrList, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}/rpl", nil, h.POSTRPLInstanceList, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}/srt", nil, h.POSTRPLSourceRoutesList, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}/srt/{id5}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/ll", nil, h.POSTLLInterfaceList, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/ll/{id3}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/ll/{id3}/nbh", nil, h.POSTNeighborList, nil, nil)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/ll/{id3}/nbh/{id4}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/lel", nil, h.POSTLogEventList, nil, nil)
	registerMethods(mux, "/edev/{id1}/lel/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/cfg", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/cfg/prcfg", nil, h.POSTPriceResponseCfgList, nil, nil)
	registerMethods(mux, "/edev/{id1}/cfg/prcfg/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/fs", nil, nil, nil, nil)
	registerMethods(mux, "/edev/{id1}/lsl", h.GETLoadShedAvailabilityList, h.POSTLoadShedAvailabilityList, nil, nil)
	registerMethods(mux, "/edev/{id1}/lsl/{id2}", h.GETLoadShedAvailability, nil, nil, h.DELETELoadShedAvailability)
}

func registerDER(mux *http.ServeMux, h *derHandler.Handler) {
	registerMethods(mux, "/der", h.GETDERList, h.POSTDERList, nil, nil)
	registerMethods(mux, "/der/{id1}", nil, nil, nil, nil)
	registerMethods(mux, "/der/{id1}/upt", nil, nil, nil, nil)
	registerMethods(mux, "/der/{id1}/derp", nil, h.POSTAssociatedDERProgramList, nil, nil)
	registerMethods(mux, "/der/{id1}/cdc", nil, nil, nil, nil)
	registerMethods(mux, "/der/{id1}/cdp", nil, nil, nil, nil)
	registerMethods(mux, "/der/{id1}/derg", nil, nil, nil, nil)
	registerMethods(mux, "/der/{id1}/ders", nil, nil, nil, nil)
	registerMethods(mux, "/der/{id1}/dera", nil, nil, nil, nil)
	registerMethods(mux, "/der/{id1}/dercap", nil, nil, nil, nil)
	registerMethods(mux, "/der/{id1}/dercom", nil, h.POSTDERComponentList, nil, nil)
	registerMethods(mux, "/der/{id1}/dercom/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/derp", h.GETDERProgramList, h.POSTDERProgramList, nil, nil)
	registerMethods(mux, "/derp/{id1}", nil, nil, nil, nil)
	registerMethods(mux, "/derp/{id1}/actderc", h.GETActiveDERControlList, nil, nil, nil)
	registerMethods(mux, "/derp/{id1}/derc", h.GETDERControlList, h.POSTDERControlList, nil, nil)
	registerMethods(mux, "/derp/{id1}/derc/{id2}", h.GETDERControl, nil, nil, h.DELETEDERControl)
	registerMethods(mux, "/derp/{id1}/dderc", nil, nil, nil, nil)
	registerMethods(mux, "/derp/{id1}/dc", h.GETDERCurveList, h.POSTDERCurveList, nil, nil)
	registerMethods(mux, "/derp/{id1}/dc/{id2}", h.GETDERCurve, nil, nil, h.DELETEDERCurve)
}

func registerDR(mux *http.ServeMux, h *drHandler.Handler) {
	registerMethods(mux, "/dr", h.GETDemandResponseProgramList, h.POSTDemandResponseProgramList, nil, nil)
	registerMethods(mux, "/dr/{id1}", h.GETDemandResponseProgram, nil, nil, h.DELETEDemandResponseProgram)
	registerMethods(mux, "/dr/{id1}/actedc", h.GETActiveEndDeviceControlList, nil, nil, nil)
	registerMethods(mux, "/dr/{id1}/edc", h.GETEndDeviceControlList, h.POSTEndDeviceControlList, nil, nil)
	registerMethods(mux, "/dr/{id1}/edc/{id2}", h.GETEndDeviceControl, nil, nil, h.DELETEEndDeviceControl)
}

func registerFlowReservation(mux *http.ServeMux, h *frHandler.Handler) {
	registerMethods(mux, "/frq", h.GETFlowReservationRequestList, h.POSTFlowReservationRequestList, nil, nil)
	registerMethods(mux, "/frq/{id1}", h.GETFlowReservationRequest, nil, h.PUTFlowReservationRequest, h.DELETEFlowReservationRequest)
	registerMethods(mux, "/frp", h.GETFlowReservationResponseList, h.POSTFlowReservationResponseList, nil, nil)
	registerMethods(mux, "/frp/{id1}", h.GETFlowReservationResponse, nil, nil, h.DELETEFlowReservationResponse)
}

func registerMUP(mux *http.ServeMux, h *mupHandler.Handler) {
	registerMethods(mux, "/mup", h.GETMirrorUsagePointList, h.POSTMirrorUsagePointList, nil, nil)
	registerMethods(mux, "/mup/{id1}", h.GETMirrorUsagePoint, h.POSTMirrorUsagePoint, h.PUTMirrorUsagePoint, h.DELETEMirrorUsagePoint)
	registerMethods(mux, "/mup/{id1}/mr", h.GETMirrorMeterReadingList, h.POSTMirrorMeterReadingList, nil, nil)
}

func registerNotify(mux *http.ServeMux, h *ntfyHandler.Handler) {
	registerMethods(mux, "/ntfy", h.GETNotificationList, h.POSTNotificationList, nil, nil)
	registerMethods(mux, "/ntfy/{id1}", h.GETNotification, nil, nil, h.DELETENotification)
}

func registerRsps(mux *http.ServeMux, h *rspsHandler.Handler) {
	registerMethods(mux, "/rsps", nil, h.POSTResponseSetList, nil, nil)
	registerMethods(mux, "/rsps/{id1}", nil, nil, nil, nil)
	registerMethods(mux, "/rsps/{id1}/rsp", h.GETResponseList, h.POSTResponseList, nil, nil)
	registerMethods(mux, "/rsps/{id1}/rsp/{id2}", h.GETResponse, nil, nil, h.DELETEResponse)
}

func registerTariffProfile(mux *http.ServeMux, h *tpHandler.Handler) {
	registerMethods(mux, "/tp", h.GETTariffProfileList, h.POSTTariffProfileList, nil, nil)
	registerMethods(mux, "/tp/{id1}", h.GETTariffProfile, nil, nil, nil)
	registerMethods(mux, "/tp/{id1}/rc", nil, nil, nil, nil)
	registerMethods(mux, "/tp/{id1}/rc/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/acttti", nil, nil, nil, nil)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/tti", nil, nil, nil, nil)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/tti/{id3}", nil, nil, nil, nil)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/tti/{id3}/cti", h.GETConsumptionTariffIntervalList, h.POSTConsumptionTariffIntervalList, nil, nil)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/tti/{id3}/cti/{id4}", nil, nil, nil, nil)
}

func registerBill(mux *http.ServeMux, h *billHandler.Handler) {
	registerMethods(mux, "/bill", h.GETCustomerAccountList, h.POSTCustomerAccountList, nil, nil)
	registerMethods(mux, "/bill/{id1}", h.GETCustomerAccount, nil, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca", h.GETCustomerAgreementList, h.POSTCustomerAgreementList, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}", h.GETCustomerAgreement, nil, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/actbp", h.GETActiveBillingPeriodList, nil, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/bp", h.GETBillingPeriodList, h.POSTBillingPeriodList, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/bp/{id3}", h.GETBillingPeriod, nil, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/pro", nil, h.POSTProjectionReadingList, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/pro/{id3}", nil, nil, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/tar", nil, h.POSTTargetReadingList, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/tar/{id3}", nil, nil, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/ver", h.GETHistoricalReadingList, h.POSTHistoricalReadingList, nil, nil)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/ver/{id3}", h.GETHistoricalReading, nil, nil, nil)
	registerMethods(mux, "/bill/{id1}/ss", nil, nil, nil, nil)
}

func registerPPY(mux *http.ServeMux, h *ppyHandler.Handler) {
	registerMethods(mux, "/ppy", h.GETPrepaymentList, h.POSTPrepaymentList, nil, nil)
	registerMethods(mux, "/ppy/{id1}", h.GETPrepayment, nil, nil, nil)
	registerMethods(mux, "/ppy/{id1}/ab", h.GETAccountBalance, nil, h.PUTAccountBalance, nil)
	registerMethods(mux, "/ppy/{id1}/os", nil, nil, nil, nil)
	registerMethods(mux, "/ppy/{id1}/actsi", nil, nil, nil, nil)
	registerMethods(mux, "/ppy/{id1}/si", nil, h.POSTSupplyInterruptionOverrideList, nil, nil)
	registerMethods(mux, "/ppy/{id1}/si/{id2}", nil, nil, nil, nil)
	registerMethods(mux, "/ppy/{id1}/cr", h.GETCreditRegisterList, h.POSTCreditRegisterList, nil, nil)
	registerMethods(mux, "/ppy/{id1}/cr/{id2}", nil, nil, nil, nil)
}
