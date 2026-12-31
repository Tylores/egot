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

	mux.HandleFunc("GET /dcap", dcap.GETDeviceCapability)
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
	registerMethods(mux, "/edev/{id1}/der", derH.GETDERList, derH.HEADDERList, derH.PUTDERList, derH.POSTDERList, derH.DELETEDERList)
	registerMethods(mux, "/edev/{id1}/frq", frH.GETFlowReservationRequestList, frH.HEADFlowReservationRequestList, frH.PUTFlowReservationRequestList, frH.POSTFlowReservationRequestList, frH.DELETEFlowReservationRequestList)
	registerMethods(mux, "/edev/{id1}/frp", frH.GETFlowReservationResponseList, frH.HEADFlowReservationResponseList, frH.PUTFlowReservationResponseList, frH.POSTFlowReservationResponseList, frH.DELETEFlowReservationResponseList)

	opSvc := operator.NewService(repo, reg)
	opSvc.SetClock(clock)
	return identity.Authenticate(reg, limitBody(mux)), opSvc, nil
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
			w.WriteHeader(http.StatusForbidden)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func limitBody(next http.Handler) http.Handler {
	const maxBytes = 4 << 20
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBytes {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		// A streaming decoder may accept the first object before reaching the
		// limit. Check unknown-length bodies before dispatching a mutation.
		if r.ContentLength < 0 {
			body, err := io.ReadAll(r.Body)
			if _, ok := err.(*http.MaxBytesError); ok {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next.ServeHTTP(w, r)
	})
}

func registerMethods(mux *http.ServeMux, path string, get, head, put, post, del http.HandlerFunc) {
	// Check the decoded wildcard after ServeMux has selected the route. This
	// includes per-device aliases delegated to DER and FlowReservation.
	owned := strings.HasPrefix(path, "/edev/{id1}") || strings.HasPrefix(path, "/bill/{id1}") || strings.HasPrefix(path, "/ppy/{id1}")
	for method, handler := range map[string]http.HandlerFunc{"GET": get, "HEAD": head, "PUT": put, "POST": post, "DELETE": del} {
		if handler == nil {
			continue
		}
		if !owned {
			mux.HandleFunc(method+" "+path, handler)
			continue
		}
		mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("id1") != strconv.FormatUint(uint64(identity.From(r).SFDI), 10) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			handler(w, r)
		})
	}
}

func registerTimeOfUse(mux *http.ServeMux, h *tmHandler.Handler) {
	registerMethods(mux, "/tm", h.GETTime, h.HEADTime, h.PUTTime, h.POSTTime, h.DELETETime)
}

func registerEDevice(mux *http.ServeMux, h *edevHandler.Handler) {
	registerMethods(mux, "/edev", h.GETEndDeviceList, h.HEADEndDeviceList, h.PUTEndDeviceList, h.POSTEndDeviceList, h.DELETEEndDeviceList)
	registerMethods(mux, "/edev/{id1}", h.GETEndDevice, h.HEADEndDevice, h.PUTEndDevice, h.POSTEndDevice, h.DELETEEndDevice)
	registerMethods(mux, "/edev/{id1}/rg", h.GETRegistration, h.HEADRegistration, h.PUTRegistration, h.POSTRegistration, h.DELETERegistration)
	registerMethods(mux, "/edev/{id1}/dstat", h.GETDeviceStatus, h.HEADDeviceStatus, h.PUTDeviceStatus, h.POSTDeviceStatus, h.DELETEDeviceStatus)
	registerMethods(mux, "/edev/{id1}/prxy", h.GETProxiedDeviceList, h.HEADProxiedDeviceList, h.PUTProxiedDeviceList, h.POSTProxiedDeviceList, h.DELETEProxiedDeviceList)
	registerMethods(mux, "/edev/{id1}/prxy/{id2}", h.GETProxiedDevice, h.HEADProxiedDevice, h.PUTProxiedDevice, h.POSTProxiedDevice, h.DELETEProxiedDevice)
	registerMethods(mux, "/edev/{id1}/aggp", h.GETAggregationPriority, h.HEADAggregationPriority, h.PUTAggregationPriority, h.POSTAggregationPriority, h.DELETEAggregationPriority)
	registerMethods(mux, "/edev/{id1}/adev", h.GETAggregatedDeviceList, h.HEADAggregatedDeviceList, h.PUTAggregatedDeviceList, h.POSTAggregatedDeviceList, h.DELETEAggregatedDeviceList)
	registerMethods(mux, "/edev/{id1}/adev/{id2}", h.GETAggregatedDevice, h.HEADAggregatedDevice, h.PUTAggregatedDevice, h.POSTAggregatedDevice, h.DELETEAggregatedDevice)
	registerMethods(mux, "/edev/{id1}/fsa", h.GETFunctionSetAssignmentsList, h.HEADFunctionSetAssignmentsList, h.PUTFunctionSetAssignmentsList, h.POSTFunctionSetAssignmentsList, h.DELETEFunctionSetAssignmentsList)
	registerMethods(mux, "/edev/{id1}/fsa/{id2}", h.GETFunctionSetAssignments, h.HEADFunctionSetAssignments, h.PUTFunctionSetAssignments, h.POSTFunctionSetAssignments, h.DELETEFunctionSetAssignments)
	registerMethods(mux, "/edev/{id1}/sub", h.GETSubscriptionList, h.HEADSubscriptionList, h.PUTSubscriptionList, h.POSTSubscriptionList, h.DELETESubscriptionList)
	registerMethods(mux, "/edev/{id1}/sub/{id2}", h.GETSubscription, h.HEADSubscription, h.PUTSubscription, h.POSTSubscription, h.DELETESubscription)
	registerMethods(mux, "/edev/{id1}/di", h.GETDeviceInformation, h.HEADDeviceInformation, h.PUTDeviceInformation, h.POSTDeviceInformation, h.DELETEDeviceInformation)
	registerMethods(mux, "/edev/{id1}/di/loc", h.GETSupportedLocaleList, h.HEADSupportedLocaleList, h.PUTSupportedLocaleList, h.POSTSupportedLocaleList, h.DELETESupportedLocaleList)
	registerMethods(mux, "/edev/{id1}/di/loc/{id2}", h.GETSupportedLocale, h.HEADSupportedLocale, h.PUTSupportedLocale, h.POSTSupportedLocale, h.DELETESupportedLocale)
	registerMethods(mux, "/edev/{id1}/ps", h.GETPowerStatus, h.HEADPowerStatus, h.PUTPowerStatus, h.POSTPowerStatus, h.DELETEPowerStatus)
	registerMethods(mux, "/edev/{id1}/ns", h.GETIPInterfaceList, h.HEADIPInterfaceList, h.PUTIPInterfaceList, h.POSTIPInterfaceList, h.DELETEIPInterfaceList)
	registerMethods(mux, "/edev/{id1}/ns/{id2}", h.GETIPInterface, h.HEADIPInterface, h.PUTIPInterface, h.POSTIPInterface, h.DELETEIPInterface)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr", h.GETIPAddrList, h.HEADIPAddrList, h.PUTIPAddrList, h.POSTIPAddrList, h.DELETEIPAddrList)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}", h.GETIPAddr, h.HEADIPAddr, h.PUTIPAddr, h.POSTIPAddr, h.DELETEIPAddr)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}/rpl", h.GETRPLInstanceList, h.HEADRPLInstanceList, h.PUTRPLInstanceList, h.POSTRPLInstanceList, h.DELETERPLInstanceList)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}", h.GETRPLInstance, h.HEADRPLInstance, h.PUTRPLInstance, h.POSTRPLInstance, h.DELETERPLInstance)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}/srt", h.GETRPLSourceRoutesList, h.HEADRPLSourceRoutesList, h.PUTRPLSourceRoutesList, h.POSTRPLSourceRoutesList, h.DELETERPLSourceRoutesList)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/addr/{id3}/rpl/{id4}/srt/{id5}", h.GETRPLSourceRoutes, h.HEADRPLSourceRoutes, h.PUTRPLSourceRoutes, h.POSTRPLSourceRoutes, h.DELETERPLSourceRoutes)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/ll", h.GETLLInterfaceList, h.HEADLLInterfaceList, h.PUTLLInterfaceList, h.POSTLLInterfaceList, h.DELETELLInterfaceList)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/ll/{id3}", h.GETLLInterface, h.HEADLLInterface, h.PUTLLInterface, h.POSTLLInterface, h.DELETELLInterface)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/ll/{id3}/nbh", h.GETNeighborList, h.HEADNeighborList, h.PUTNeighborList, h.POSTNeighborList, h.DELETENeighborList)
	registerMethods(mux, "/edev/{id1}/ns/{id2}/ll/{id3}/nbh/{id4}", h.GETNeighbor, h.HEADNeighbor, h.PUTNeighbor, h.POSTNeighbor, h.DELETENeighbor)
	registerMethods(mux, "/edev/{id1}/lel", h.GETLogEventList, h.HEADLogEventList, h.PUTLogEventList, h.POSTLogEventList, h.DELETELogEventList)
	registerMethods(mux, "/edev/{id1}/lel/{id2}", h.GETLogEvent, h.HEADLogEvent, h.PUTLogEvent, h.POSTLogEvent, h.DELETELogEvent)
	registerMethods(mux, "/edev/{id1}/cfg", h.GETConfiguration, h.HEADConfiguration, h.PUTConfiguration, h.POSTConfiguration, h.DELETEConfiguration)
	registerMethods(mux, "/edev/{id1}/cfg/prcfg", h.GETPriceResponseCfgList, h.HEADPriceResponseCfgList, h.PUTPriceResponseCfgList, h.POSTPriceResponseCfgList, h.DELETEPriceResponseCfgList)
	registerMethods(mux, "/edev/{id1}/cfg/prcfg/{id2}", h.GETPriceResponseCfg, h.HEADPriceResponseCfg, h.PUTPriceResponseCfg, h.POSTPriceResponseCfg, h.DELETEPriceResponseCfg)
	registerMethods(mux, "/edev/{id1}/fs", h.GETFileStatus, h.HEADFileStatus, h.PUTFileStatus, h.POSTFileStatus, h.DELETEFileStatus)
	registerMethods(mux, "/edev/{id1}/lsl", h.GETLoadShedAvailabilityList, h.HEADLoadShedAvailabilityList, h.PUTLoadShedAvailabilityList, h.POSTLoadShedAvailabilityList, h.DELETELoadShedAvailabilityList)
	registerMethods(mux, "/edev/{id1}/lsl/{id2}", h.GETLoadShedAvailability, h.HEADLoadShedAvailability, h.PUTLoadShedAvailability, h.POSTLoadShedAvailability, h.DELETELoadShedAvailability)
}

func registerDER(mux *http.ServeMux, h *derHandler.Handler) {
	registerMethods(mux, "/der", h.GETDERList, h.HEADDERList, h.PUTDERList, h.POSTDERList, h.DELETEDERList)
	registerMethods(mux, "/der/{id1}", h.GETDER, h.HEADDER, h.PUTDER, h.POSTDER, h.DELETEDER)
	registerMethods(mux, "/der/{id1}/upt", h.GETAssociatedUsagePoint, h.HEADAssociatedUsagePoint, h.PUTAssociatedUsagePoint, h.POSTAssociatedUsagePoint, h.DELETEAssociatedUsagePoint)
	registerMethods(mux, "/der/{id1}/derp", h.GETAssociatedDERProgramList, h.HEADAssociatedDERProgramList, h.PUTAssociatedDERProgramList, h.POSTAssociatedDERProgramList, h.DELETEAssociatedDERProgramList)
	registerMethods(mux, "/der/{id1}/cdc", h.GETCurrentDERControls, h.HEADCurrentDERControls, h.PUTCurrentDERControls, h.POSTCurrentDERControls, h.DELETECurrentDERControls)
	registerMethods(mux, "/der/{id1}/cdp", h.GETCurrentDERProgram, h.HEADCurrentDERProgram, h.PUTCurrentDERProgram, h.POSTCurrentDERProgram, h.DELETECurrentDERProgram)
	registerMethods(mux, "/der/{id1}/derg", h.GETDERSettings, h.HEADDERSettings, h.PUTDERSettings, h.POSTDERSettings, h.DELETEDERSettings)
	registerMethods(mux, "/der/{id1}/ders", h.GETDERStatus, h.HEADDERStatus, h.PUTDERStatus, h.POSTDERStatus, h.DELETEDERStatus)
	registerMethods(mux, "/der/{id1}/dera", h.GETDERAvailability, h.HEADDERAvailability, h.PUTDERAvailability, h.POSTDERAvailability, h.DELETEDERAvailability)
	registerMethods(mux, "/der/{id1}/dercap", h.GETDERCapability, h.HEADDERCapability, h.PUTDERCapability, h.POSTDERCapability, h.DELETEDERCapability)
	registerMethods(mux, "/der/{id1}/dercom", h.GETDERComponentList, h.HEADDERComponentList, h.PUTDERComponentList, h.POSTDERComponentList, h.DELETEDERComponentList)
	registerMethods(mux, "/der/{id1}/dercom/{id2}", h.GETDERComponent, h.HEADDERComponent, h.PUTDERComponent, h.POSTDERComponent, h.DELETEDERComponent)
	registerMethods(mux, "/derp", h.GETDERProgramList, h.HEADDERProgramList, h.PUTDERProgramList, h.POSTDERProgramList, h.DELETEDERProgramList)
	registerMethods(mux, "/derp/{id1}", h.GETDERProgram, h.HEADDERProgram, h.PUTDERProgram, h.POSTDERProgram, h.DELETEDERProgram)
	registerMethods(mux, "/derp/{id1}/actderc", h.GETActiveDERControlList, h.HEADActiveDERControlList, h.PUTActiveDERControlList, h.POSTActiveDERControlList, h.DELETEActiveDERControlList)
	registerMethods(mux, "/derp/{id1}/derc", h.GETDERControlList, h.HEADDERControlList, h.PUTDERControlList, h.POSTDERControlList, h.DELETEDERControlList)
	registerMethods(mux, "/derp/{id1}/derc/{id2}", h.GETDERControl, h.HEADDERControl, h.PUTDERControl, h.POSTDERControl, h.DELETEDERControl)
	registerMethods(mux, "/derp/{id1}/dderc", h.GETDefaultDERControl, h.HEADDefaultDERControl, h.PUTDefaultDERControl, h.POSTDefaultDERControl, h.DELETEDefaultDERControl)
	registerMethods(mux, "/derp/{id1}/dc", h.GETDERCurveList, h.HEADDERCurveList, h.PUTDERCurveList, h.POSTDERCurveList, h.DELETEDERCurveList)
	registerMethods(mux, "/derp/{id1}/dc/{id2}", h.GETDERCurve, h.HEADDERCurve, h.PUTDERCurve, h.POSTDERCurve, h.DELETEDERCurve)
}

func registerDR(mux *http.ServeMux, h *drHandler.Handler) {
	registerMethods(mux, "/dr", h.GETDemandResponseProgramList, h.HEADDemandResponseProgramList, h.PUTDemandResponseProgramList, h.POSTDemandResponseProgramList, h.DELETEDemandResponseProgramList)
	registerMethods(mux, "/dr/{id1}", h.GETDemandResponseProgram, h.HEADDemandResponseProgram, h.PUTDemandResponseProgram, h.POSTDemandResponseProgram, h.DELETEDemandResponseProgram)
	registerMethods(mux, "/dr/{id1}/actedc", h.GETActiveEndDeviceControlList, h.HEADActiveEndDeviceControlList, h.PUTActiveEndDeviceControlList, h.POSTActiveEndDeviceControlList, h.DELETEActiveEndDeviceControlList)
	registerMethods(mux, "/dr/{id1}/edc", h.GETEndDeviceControlList, h.HEADEndDeviceControlList, h.PUTEndDeviceControlList, h.POSTEndDeviceControlList, h.DELETEEndDeviceControlList)
	registerMethods(mux, "/dr/{id1}/edc/{id2}", h.GETEndDeviceControl, h.HEADEndDeviceControl, h.PUTEndDeviceControl, h.POSTEndDeviceControl, h.DELETEEndDeviceControl)
}

func registerFlowReservation(mux *http.ServeMux, h *frHandler.Handler) {
	registerMethods(mux, "/frq", h.GETFlowReservationRequestList, h.HEADFlowReservationRequestList, h.PUTFlowReservationRequestList, h.POSTFlowReservationRequestList, h.DELETEFlowReservationRequestList)
	registerMethods(mux, "/frq/{id1}", h.GETFlowReservationRequest, h.HEADFlowReservationRequest, h.PUTFlowReservationRequest, h.POSTFlowReservationRequest, h.DELETEFlowReservationRequest)
	registerMethods(mux, "/frp", h.GETFlowReservationResponseList, h.HEADFlowReservationResponseList, h.PUTFlowReservationResponseList, h.POSTFlowReservationResponseList, h.DELETEFlowReservationResponseList)
	registerMethods(mux, "/frp/{id1}", h.GETFlowReservationResponse, h.HEADFlowReservationResponse, h.PUTFlowReservationResponse, h.POSTFlowReservationResponse, h.DELETEFlowReservationResponse)
}

func registerMUP(mux *http.ServeMux, h *mupHandler.Handler) {
	registerMethods(mux, "/mup", h.GETMirrorUsagePointList, h.HEADMirrorUsagePointList, h.PUTMirrorUsagePointList, h.POSTMirrorUsagePointList, h.DELETEMirrorUsagePointList)
	registerMethods(mux, "/mup/{id1}", h.GETMirrorUsagePoint, h.HEADMirrorUsagePoint, h.PUTMirrorUsagePoint, h.POSTMirrorUsagePoint, h.DELETEMirrorUsagePoint)
	mux.Handle("GET /mup/{id1}/mr", http.HandlerFunc(h.GETMirrorMeterReadingList))
	mux.Handle("POST /mup/{id1}/mr", http.HandlerFunc(h.POSTMirrorMeterReadingList))
}

func registerNotify(mux *http.ServeMux, h *ntfyHandler.Handler) {
	registerMethods(mux, "/ntfy", h.GETNotificationList, h.HEADNotificationList, h.PUTNotificationList, h.POSTNotificationList, h.DELETENotificationList)
	registerMethods(mux, "/ntfy/{id1}", h.GETNotification, h.HEADNotification, h.PUTNotification, h.POSTNotification, h.DELETENotification)
}

func registerRsps(mux *http.ServeMux, h *rspsHandler.Handler) {
	registerMethods(mux, "/rsps", h.GETResponseSetList, h.HEADResponseSetList, h.PUTResponseSetList, h.POSTResponseSetList, h.DELETEResponseSetList)
	registerMethods(mux, "/rsps/{id1}", h.GETResponseSet, h.HEADResponseSet, h.PUTResponseSet, h.POSTResponseSet, h.DELETEResponseSet)
	registerMethods(mux, "/rsps/{id1}/rsp", h.GETResponseList, h.HEADResponseList, h.PUTResponseList, h.POSTResponseList, h.DELETEResponseList)
	registerMethods(mux, "/rsps/{id1}/rsp/{id2}", h.GETResponse, h.HEADResponse, h.PUTResponse, h.POSTResponse, h.DELETEResponse)
}

func registerTariffProfile(mux *http.ServeMux, h *tpHandler.Handler) {
	registerMethods(mux, "/tp", h.GETTariffProfileList, h.HEADTariffProfileList, h.PUTTariffProfileList, h.POSTTariffProfileList, h.DELETETariffProfileList)
	registerMethods(mux, "/tp/{id1}", h.GETTariffProfile, h.HEADTariffProfile, h.PUTTariffProfile, h.POSTTariffProfile, h.DELETETariffProfile)
	registerMethods(mux, "/tp/{id1}/rc", h.GETRateComponentList, h.HEADRateComponentList, h.PUTRateComponentList, h.POSTRateComponentList, h.DELETERateComponentList)
	registerMethods(mux, "/tp/{id1}/rc/{id2}", h.GETRateComponent, h.HEADRateComponent, h.PUTRateComponent, h.POSTRateComponent, h.DELETERateComponent)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/acttti", h.GETActiveTimeTariffIntervalList, h.HEADActiveTimeTariffIntervalList, h.PUTActiveTimeTariffIntervalList, h.POSTActiveTimeTariffIntervalList, h.DELETEActiveTimeTariffIntervalList)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/tti", h.GETTimeTariffIntervalList, h.HEADTimeTariffIntervalList, h.PUTTimeTariffIntervalList, h.POSTTimeTariffIntervalList, h.DELETETimeTariffIntervalList)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/tti/{id3}", h.GETTimeTariffInterval, h.HEADTimeTariffInterval, h.PUTTimeTariffInterval, h.POSTTimeTariffInterval, h.DELETETimeTariffInterval)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/tti/{id3}/cti", h.GETConsumptionTariffIntervalList, h.HEADConsumptionTariffIntervalList, h.PUTConsumptionTariffIntervalList, h.POSTConsumptionTariffIntervalList, h.DELETEConsumptionTariffIntervalList)
	registerMethods(mux, "/tp/{id1}/rc/{id2}/tti/{id3}/cti/{id4}", h.GETConsumptionTariffInterval, h.HEADConsumptionTariffInterval, h.PUTConsumptionTariffInterval, h.POSTConsumptionTariffInterval, h.DELETEConsumptionTariffInterval)
}

func registerBill(mux *http.ServeMux, h *billHandler.Handler) {
	registerMethods(mux, "/bill", h.GETCustomerAccountList, h.HEADCustomerAccountList, h.PUTCustomerAccountList, h.POSTCustomerAccountList, h.DELETECustomerAccountList)
	registerMethods(mux, "/bill/{id1}", h.GETCustomerAccount, h.HEADCustomerAccount, h.PUTCustomerAccount, h.POSTCustomerAccount, h.DELETECustomerAccount)
	registerMethods(mux, "/bill/{id1}/ca", h.GETCustomerAgreementList, h.HEADCustomerAgreementList, h.PUTCustomerAgreementList, h.POSTCustomerAgreementList, h.DELETECustomerAgreementList)
	registerMethods(mux, "/bill/{id1}/ca/{id2}", h.GETCustomerAgreement, h.HEADCustomerAgreement, h.PUTCustomerAgreement, h.POSTCustomerAgreement, h.DELETECustomerAgreement)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/actbp", h.GETActiveBillingPeriodList, h.HEADActiveBillingPeriodList, h.PUTActiveBillingPeriodList, h.POSTActiveBillingPeriodList, h.DELETEActiveBillingPeriodList)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/bp", h.GETBillingPeriodList, h.HEADBillingPeriodList, h.PUTBillingPeriodList, h.POSTBillingPeriodList, h.DELETEBillingPeriodList)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/bp/{id3}", h.GETBillingPeriod, h.HEADBillingPeriod, h.PUTBillingPeriod, h.POSTBillingPeriod, h.DELETEBillingPeriod)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/pro", h.GETProjectionReadingList, h.HEADProjectionReadingList, h.PUTProjectionReadingList, h.POSTProjectionReadingList, h.DELETEProjectionReadingList)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/pro/{id3}", h.GETProjectionReading, h.HEADProjectionReading, h.PUTProjectionReading, h.POSTProjectionReading, h.DELETEProjectionReading)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/tar", h.GETTargetReadingList, h.HEADTargetReadingList, h.PUTTargetReadingList, h.POSTTargetReadingList, h.DELETETargetReadingList)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/tar/{id3}", h.GETTargetReading, h.HEADTargetReading, h.PUTTargetReading, h.POSTTargetReading, h.DELETETargetReading)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/ver", h.GETHistoricalReadingList, h.HEADHistoricalReadingList, h.PUTHistoricalReadingList, h.POSTHistoricalReadingList, h.DELETEHistoricalReadingList)
	registerMethods(mux, "/bill/{id1}/ca/{id2}/ver/{id3}", h.GETHistoricalReading, h.HEADHistoricalReading, h.PUTHistoricalReading, h.POSTHistoricalReading, h.DELETEHistoricalReading)
	registerMethods(mux, "/bill/{id1}/ss", h.GETServiceSupplier, h.HEADServiceSupplier, h.PUTServiceSupplier, h.POSTServiceSupplier, h.DELETEServiceSupplier)
}

func registerPPY(mux *http.ServeMux, h *ppyHandler.Handler) {
	registerMethods(mux, "/ppy", h.GETPrepaymentList, h.HEADPrepaymentList, h.PUTPrepaymentList, h.POSTPrepaymentList, h.DELETEPrepaymentList)
	registerMethods(mux, "/ppy/{id1}", h.GETPrepayment, h.HEADPrepayment, h.PUTPrepayment, h.POSTPrepayment, h.DELETEPrepayment)
	registerMethods(mux, "/ppy/{id1}/ab", h.GETAccountBalance, h.HEADAccountBalance, h.PUTAccountBalance, h.POSTAccountBalance, h.DELETEAccountBalance)
	registerMethods(mux, "/ppy/{id1}/os", h.GETPrepayOperationStatus, h.HEADPrepayOperationStatus, h.PUTPrepayOperationStatus, h.POSTPrepayOperationStatus, h.DELETEPrepayOperationStatus)
	registerMethods(mux, "/ppy/{id1}/actsi", h.GETActiveSupplyInterruptionOverrideList, h.HEADActiveSupplyInterruptionOverrideList, h.PUTActiveSupplyInterruptionOverrideList, h.POSTActiveSupplyInterruptionOverrideList, h.DELETEActiveSupplyInterruptionOverrideList)
	registerMethods(mux, "/ppy/{id1}/si", h.GETSupplyInterruptionOverrideList, h.HEADSupplyInterruptionOverrideList, h.PUTSupplyInterruptionOverrideList, h.POSTSupplyInterruptionOverrideList, h.DELETESupplyInterruptionOverrideList)
	registerMethods(mux, "/ppy/{id1}/si/{id2}", h.GETSupplyInterruptionOverride, h.HEADSupplyInterruptionOverride, h.PUTSupplyInterruptionOverride, h.POSTSupplyInterruptionOverride, h.DELETESupplyInterruptionOverride)
	registerMethods(mux, "/ppy/{id1}/cr", h.GETCreditRegisterList, h.HEADCreditRegisterList, h.PUTCreditRegisterList, h.POSTCreditRegisterList, h.DELETECreditRegisterList)
	registerMethods(mux, "/ppy/{id1}/cr/{id2}", h.GETCreditRegister, h.HEADCreditRegister, h.PUTCreditRegister, h.POSTCreditRegister, h.DELETECreditRegister)
}
