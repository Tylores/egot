package handler

import (
	"encoding/gob"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.FlowReservationRequest{})
	gob.Register(&sep.FlowReservationResponse{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

func (h *Handler) buildResponseKey(sfdi sep.SFDIType, id string) string {
	return fmt.Sprintf("frp:%d:%s", sfdi, id)
}

func (h *Handler) GETFlowReservationRequestList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	results := h.repo.GetByOwner(fmt.Sprintf("%d", sfdi))
	var frqs []*sep.FlowReservationRequest
	for _, res := range results {
		if frq, ok := res.(*sep.FlowReservationRequest); ok {
			frqs = append(frqs, frq)
		}
	}
	list := &sep.FlowReservationRequestList{
		List: &sep.List{
			Resource: &sep.Resource{HrefAttr: "/frq"},
		},
		PollRateAttr:           sep.PollRate,
		FlowReservationRequest: frqs,
	}

	sep.WriteList(w, req, list, &list.FlowReservationRequest)
}

func watts(p *sep.ActivePower) float64 { return float64(p.Value) * math.Pow10(int(p.Multiplier)) }

func isValidDuration(d uint16) bool {
	if d == 300 || d == 900 {
		return true
	}
	return d >= 3600 && d%3600 == 0
}

func (h *Handler) POSTFlowReservationRequestList(w http.ResponseWriter, req *http.Request) {
	h.saveRequest(w, req, "")
}

func (h *Handler) saveRequest(w http.ResponseWriter, req *http.Request, id string) {
	sfdi := identity.From(req).SFDI

	var frq sep.FlowReservationRequest
	if err := sep.DecodeXML(req.Body, &frq); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	// Support 5-min (300s) and 15-min (900s) EIM windows as well as hourly Day-Ahead/Reserve multiples (3600s+).
	if !isValidDuration(frq.DurationRequested) || frq.PowerRequested == nil || frq.IntervalRequested == nil || frq.IntervalRequested.Start == nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	// Validate against LoadShedAvailability and active Demand Response events if present for this device.
	ownerID := fmt.Sprintf("%d", sfdi)
	results := h.repo.GetByOwner(ownerID)

	var maxSheddable float64
	hasLSA := false
	var activeEvents []*sep.EndDeviceControl

	for _, res := range results {
		if lsa, ok := res.(*sep.LoadShedAvailability); ok {
			hasLSA = true
			if lsa.SheddablePower != nil && watts(lsa.SheddablePower) > maxSheddable {
				maxSheddable = watts(lsa.SheddablePower)
			}
		} else if edc, ok := res.(*sep.EndDeviceControl); ok {
			activeEvents = append(activeEvents, edc)
		}
	}

	// Check PowerRequested magnitude against SheddablePower when LSA is registered.
	if hasLSA && maxSheddable > 0 && math.Abs(watts(frq.PowerRequested)) > maxSheddable {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	// When active DR events exist for this device, ensure the requested interval overlaps an active DR window.
	if len(activeEvents) > 0 {
		hasOverlap := false
		if frq.IntervalRequested != nil && frq.IntervalRequested.Start != nil {
			reqStart := int64(*frq.IntervalRequested.Start)
			reqEnd := reqStart + int64(frq.IntervalRequested.Duration)

			for _, ev := range activeEvents {
				if ev.RandomizableEvent != nil && ev.RandomizableEvent.Event != nil && ev.RandomizableEvent.Event.Interval != nil && ev.RandomizableEvent.Event.Interval.Start != nil {
					evStart := int64(*ev.RandomizableEvent.Event.Interval.Start)
					evEnd := evStart + int64(ev.RandomizableEvent.Event.Interval.Duration)

					if reqStart < evEnd && reqEnd > evStart {
						hasOverlap = true
						break
					}
				}
			}
		}

		if !hasOverlap {
			sep.WriteError(w, http.StatusBadRequest, 0)

			return
		}
	}

	mrid := sep.NewID()
	if frq.IdentifiedObject != nil && frq.MRID != nil && frq.MRID.HexBinary128 != nil && *frq.MRID.HexBinary128 != "" {
		mrid = sep.NormalizeMRID(string(*frq.MRID.HexBinary128))
	}
	if frq.IdentifiedObject == nil {
		frq.IdentifiedObject = &sep.IdentifiedObject{}
	}
	if id != "" {
		if frq.MRID != nil && !strings.EqualFold(mrid, id) {
			sep.WriteError(w, http.StatusBadRequest, 0)
			return
		}
		if !h.repo.HasKey(fmt.Sprintf("frq:%d:%s", sfdi, id)) {
			sep.WriteError(w, http.StatusNotFound, 0)
			return
		}
		mrid = id
	}
	m := mrid
	frq.MRID = &sep.MRIDType{HexBinary128: &m}
	if frq.IdentifiedObject.Resource == nil {
		frq.IdentifiedObject.Resource = &sep.Resource{}
	}
	frq.IdentifiedObject.Resource.HrefAttr = "/frq/" + mrid

	now := sep.GetTime()
	if frq.CreationTime == nil {
		frq.CreationTime = &now
	}
	if frq.EnergyRequested == nil {
		frq.EnergyRequested = &sep.SignedRealEnergy{}
	}
	if frq.RequestStatus == nil {
		frq.RequestStatus = &sep.RequestStatus{
			DateTime:      &now,
			RequestStatus: 0, // Requested
		}
	} else if frq.RequestStatus.DateTime == nil {
		frq.RequestStatus.DateTime = &now
	}

	key := fmt.Sprintf("frq:%d:%s", sfdi, mrid)
	if err := h.repo.SetWithOwner(key, &frq, ownerID); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	if id != "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Location", "/frq/"+mrid)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETFlowReservationRequest(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	mrid := req.PathValue("id1")
	key := fmt.Sprintf("frq:%d:%s", sfdi, mrid)

	val, ok := h.repo.Get(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}

	frq, ok := val.(*sep.FlowReservationRequest)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	_ = sep.WriteXML(w, frq)
}

func (h *Handler) PUTFlowReservationRequest(w http.ResponseWriter, req *http.Request) {
	h.saveRequest(w, req, req.PathValue("id1"))
}

func (h *Handler) DELETEFlowReservationRequest(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	mrid := req.PathValue("id1")
	key := fmt.Sprintf("frq:%d:%s", sfdi, mrid)
	if !h.repo.HasKey(key) {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) GETFlowReservationResponseList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), "frp:")
	responses := make([]*sep.FlowReservationResponse, 0, len(entries))
	for _, entry := range entries {
		if frp, ok := entry.Value.(*sep.FlowReservationResponse); ok {
			responses = append(responses, frp)
		}
	}

	list := &sep.FlowReservationResponseList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/frp"},
			},
		},
		PollRateAttr:            sep.PollRate,
		FlowReservationResponse: responses,
	}

	sep.WriteList(w, req, list, &list.FlowReservationResponse)
}

func (h *Handler) POSTFlowReservationResponseList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	var frp sep.FlowReservationResponse
	if err := sep.DecodeXML(req.Body, &frp); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	owner := fmt.Sprintf("%d", sfdi)
	if frp.Event == nil || frp.Subject == nil || frp.PowerAvailable == nil || frp.Interval == nil || frp.Interval.Start == nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	if frp.EnergyAvailable == nil {
		frp.EnergyAvailable = &sep.SignedRealEnergy{}
	}
	event := &sep.RandomizableEvent{Event: frp.Event}
	id := sep.EnsureEventID(&event)
	if err := h.repo.SetWithOwner(h.buildResponseKey(sfdi, id), &frp, owner); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", "/frp/"+id)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETFlowReservationResponse(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id := req.PathValue("id1")
	if id == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	val, ok := h.repo.Get(h.buildResponseKey(sfdi, id))
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	frp, ok := val.(*sep.FlowReservationResponse)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	_ = sep.WriteXML(w, frp)
}

func (h *Handler) DELETEFlowReservationResponse(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id := req.PathValue("id1")
	if id == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	key := h.buildResponseKey(sfdi, id)
	ok := h.repo.HasKey(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)

	w.WriteHeader(http.StatusNoContent)
}
