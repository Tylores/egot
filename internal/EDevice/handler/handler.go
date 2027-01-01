package handler

import (
	"encoding/gob"
	"fmt"
	"net/http"
	"strconv"

	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.LoadShedAvailability{})
	gob.Register(&sep.EndDevice{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

func (h *Handler) GETEndDeviceList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), "edev:")
	devices := make([]*sep.EndDevice, 0, len(entries))
	for _, entry := range entries {
		if ed, ok := entry.Value.(*sep.EndDevice); ok {
			devices = append(devices, ed)
		}
	}

	list := &sep.EndDeviceList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/edev"},
			},
		},
		PollRateAttr: sep.PollRate,
		EndDevice:    devices,
	}

	sep.WriteList(w, req, list, &list.EndDevice)
}

func (h *Handler) POSTEndDeviceList(w http.ResponseWriter, req *http.Request) {
	device := identity.From(req)
	lfdi, sfdi := device.LFDI, device.SFDI

	var ed sep.EndDevice
	if err := sep.DecodeXML(req.Body, &ed); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	sfdiID := fmt.Sprintf("%d", sfdi)
	edevHref := "/edev/" + sfdiID
	if ed.ExternalDevice == nil {
		ed.ExternalDevice = &sep.ExternalDevice{}
	}
	if ed.ExternalDevice.AbstractDevice == nil {
		ed.ExternalDevice.AbstractDevice = &sep.AbstractDevice{}
	}
	if ed.ExternalDevice.AbstractDevice.SubscribableResource == nil {
		ed.ExternalDevice.AbstractDevice.SubscribableResource = &sep.SubscribableResource{}
	}
	if ed.ExternalDevice.AbstractDevice.SubscribableResource.Resource == nil {
		ed.ExternalDevice.AbstractDevice.SubscribableResource.Resource = &sep.Resource{}
	}
	ed.ExternalDevice.AbstractDevice.SubscribableResource.Resource.HrefAttr = edevHref
	ed.ExternalDevice.AbstractDevice.LFDI = sep.HexBinary160(lfdi)
	ed.ExternalDevice.AbstractDevice.SFDI = &sfdi
	if ed.ExternalDevice.ChangedTime == nil {
		now := sep.GetTime()
		ed.ExternalDevice.ChangedTime = &now
	}
	if ed.Enabled == nil {
		ed.Enabled = sep.Bool(true)
	}
	ed.ExternalDevice.RegistrationLink = &sep.RegistrationLink{Link: &sep.Link{HrefAttr: edevHref + "/rg"}}
	ed.ExternalDevice.AbstractDevice.LoadShedAvailabilityListLink = &sep.LoadShedAvailabilityListLink{ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: edevHref + "/lsl"}}}
	ed.ExternalDevice.AbstractDevice.DERListLink = &sep.DERListLink{ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/der"}}}
	ed.ExternalDevice.FlowReservationRequestListLink = &sep.FlowReservationRequestListLink{ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/frq"}}}
	ed.ExternalDevice.FlowReservationResponseListLink = &sep.FlowReservationResponseListLink{ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/frp"}}}

	key := fmt.Sprintf("edev:%s", sfdiID)
	if err := h.repo.SetWithOwner(key, &ed, sfdiID); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", edevHref)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETEndDevice(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id1")
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	if val, ok := h.repo.Get("edev:" + id); ok {
		if ed, ok := val.(*sep.EndDevice); ok {
			if ed.ExternalDevice != nil && ed.ExternalDevice.ChangedTime == nil {
				now := sep.GetTime()
				ed.ExternalDevice.ChangedTime = &now
			}
			_ = sep.WriteXML(w, ed)
			return
		}
	}

	sep.WriteError(w, http.StatusNotFound, 0)
}

func (h *Handler) GETRegistration(w http.ResponseWriter, req *http.Request) {
	pinVal := sep.PINType(111115)
	now := sep.GetTime()
	sep.WriteXML(w, &sep.Registration{
		Resource:           &sep.Resource{HrefAttr: "/edev/" + req.PathValue("id1") + "/rg"},
		DateTimeRegistered: &now,
		PIN:                &pinVal,
	})
}

func (h *Handler) POSTRegistration(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id1")
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	var reg sep.Registration
	if err := sep.DecodeXML(req.Body, &reg); err != nil || reg.PIN == nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	if *reg.PIN != 111115 {
		sep.WriteError(w, http.StatusForbidden, 0)
		return
	}
	w.Header().Set("Location", "/edev/"+id+"/rg")
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTProxiedDeviceList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.ProxiedDevice{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTAggregatedDeviceList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.AggregatedDevice{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTFunctionSetAssignmentsList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.FunctionSetAssignments{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTSubscriptionList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.Subscription{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTSupportedLocaleList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.SupportedLocale{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTIPInterfaceList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.IPInterface{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTIPAddrList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.IPAddr{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTRPLInstanceList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.RPLInstance{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTRPLSourceRoutesList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.RPLSourceRoutes{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTLLInterfaceList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.LLInterface{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTNeighborList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.Neighbor{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTLogEventList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.LogEvent{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTPriceResponseCfgList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.PriceResponseCfg{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETLoadShedAvailabilityList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	results := h.repo.GetByOwnerAndPrefix(fmt.Sprint(sfdi), "lsa:")
	list := &sep.LoadShedAvailabilityList{
		List: &sep.List{},
	}

	for _, res := range results {
		if lsa, ok := res.Value.(*sep.LoadShedAvailability); ok {
			list.LoadShedAvailability = append(list.LoadShedAvailability, lsa)
		}
	}

	sep.WriteList(w, req, list, &list.LoadShedAvailability)
}

func (h *Handler) POSTLoadShedAvailabilityList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	var lsa sep.LoadShedAvailability
	if err := sep.DecodeXML(req.Body, &lsa); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	// Each device publishes its latest availability under a stable resource ID.
	mrid := sep.NormalizeMRID(fmt.Sprintf("lsa-%d", sfdi))
	key := fmt.Sprintf("lsa:%d:%s", sfdi, mrid)
	if err := h.repo.SetWithOwner(key, &lsa, fmt.Sprintf("%d", sfdi)); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", "/edev/"+req.PathValue("id1")+"/lsl/"+mrid)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETLoadShedAvailability(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("lsa:%d:%s", identity.From(req).SFDI, req.PathValue("id2"))
	val, ok := h.repo.Get(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	item, ok := val.(*sep.LoadShedAvailability)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}
	_ = sep.WriteXML(w, item)
}

func (h *Handler) DELETELoadShedAvailability(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("lsa:%d:%s", identity.From(req).SFDI, req.PathValue("id2"))
	if !h.repo.HasKey(key) {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)
	w.WriteHeader(http.StatusNoContent)
}
