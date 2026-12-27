package handler

import (
	"crypto/sha256"
	"encoding/gob"
	"encoding/xml"
	"fmt"
	"math"
	"net/http"
	"strconv"

	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.FlowReservationRequest{})
	gob.Register(&sep.FlowReservationResponse{})
}

type Handler struct {
	repo *store.Store
	reg  *registry.Registry
}

func NewHandler(repo *store.Store, reg *registry.Registry) *Handler {
	return &Handler{repo, reg}
}

// getLFDI extracts and validates LFDI from certificate against the registry
func (h *Handler) getLFDI(req *http.Request) (string, error) {
	if req.TLS == nil || len(req.TLS.PeerCertificates) == 0 {
		return "", fmt.Errorf("mTLS certificate required")
	}
	cert := req.TLS.PeerCertificates[0]
	lfdi := fmt.Sprintf("%X", sha256.Sum256(cert.Raw))[0:40]

	if !h.reg.IsAuthorized(lfdi) {
		return "", fmt.Errorf("device %s not authorized", lfdi)
	}

	return lfdi, nil
}

// getSFDI extracts SFDI from LFDI
func (h *Handler) getSFDI(lfdi string) (sep.SFDIType, error) {
	return sep.ToSFDI(lfdi)
}

// buildStoreKey builds a store key from SFDI and optional MRID
func (h *Handler) buildStoreKey(sfdi sep.SFDIType, mrid ...string) string {
	key := fmt.Sprintf("%d", sfdi)
	if len(mrid) > 0 && mrid[0] != "" {
		key = fmt.Sprintf("%d:%s", sfdi, mrid[0])
	}
	return key
}

func (h *Handler) buildResponseKey(sfdi sep.SFDIType, id string) string {
	return fmt.Sprintf("frp:%d:%s", sfdi, id)
}

// FlowReservationRequestList resource handlers

func (h *Handler) GETFlowReservationRequestList(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	results := h.repo.GetByOwner(fmt.Sprintf("%d", sfdi))
	var frqs []*sep.FlowReservationRequest
	for _, res := range results {
		if frq, ok := res.(*sep.FlowReservationRequest); ok {
			frqs = append(frqs, frq)
		}
	}
	list := &sep.FlowReservationRequestList{
		List: &sep.List{
			Resource:    &sep.Resource{HrefAttr: "/frq"},
			AllAttr:     uint32(len(frqs)),
			ResultsAttr: uint32(len(frqs)),
		},
		PollRateAttr:           sep.PollRate,
		FlowReservationRequest: frqs,
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, list)
}

func (h *Handler) HEADFlowReservationRequestList(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_ = h.buildStoreKey(sfdi)

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTFlowReservationRequestList(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func isValidDuration(d uint16) bool {
	if d == 300 || d == 900 {
		return true
	}
	return d >= 3600 && d%3600 == 0
}

func (h *Handler) POSTFlowReservationRequestList(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var frq sep.FlowReservationRequest
	if err := xml.NewDecoder(req.Body).Decode(&frq); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Support 5-min (300s) and 15-min (900s) EIM windows as well as hourly Day-Ahead/Reserve multiples (3600s+).
	if !isValidDuration(frq.DurationRequested) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Invalid DurationRequested: %d. Supported durations are 300s (5m), 900s (15m), or hourly multiples (3600s).", frq.DurationRequested)
		return
	}

	// Validate against LoadShedAvailability and active Demand Response events if present for this device.
	ownerID := fmt.Sprintf("%d", sfdi)
	results := h.repo.GetByOwner(ownerID)

	var maxSheddable int16
	hasLSA := false
	var activeEvents []*sep.EndDeviceControl

	for _, res := range results {
		if lsa, ok := res.(*sep.LoadShedAvailability); ok {
			hasLSA = true
			if lsa.SheddablePower != nil && lsa.SheddablePower.Value > maxSheddable {
				maxSheddable = lsa.SheddablePower.Value
			}
		} else if edc, ok := res.(*sep.EndDeviceControl); ok {
			activeEvents = append(activeEvents, edc)
		}
	}

	// Check PowerRequested magnitude against SheddablePower when LSA is registered.
	if hasLSA && maxSheddable > 0 && frq.PowerRequested != nil && math.Abs(float64(frq.PowerRequested.Value)) > float64(maxSheddable) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "PowerRequested (%d) exceeds SheddablePower (%d)", frq.PowerRequested.Value, maxSheddable)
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
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, "FlowReservationRequest interval does not overlap with any active Demand Response event")
			return
		}
	}

	mrid := sep.NormalizeMRID("frq-" + strconv.FormatUint(uint64(sfdi), 10) + "-" + strconv.Itoa(len(results)+1))
	if frq.IdentifiedObject != nil && frq.MRID != nil && frq.MRID.HexBinary128 != nil && *frq.MRID.HexBinary128 != "" {
		mrid = sep.NormalizeMRID(string(*frq.MRID.HexBinary128))
	}
	if frq.IdentifiedObject == nil {
		frq.IdentifiedObject = &sep.IdentifiedObject{}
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
	if frq.RequestStatus == nil {
		frq.RequestStatus = &sep.RequestStatus{
			DateTime:      &now,
			RequestStatus: 0, // Requested
		}
	} else if frq.RequestStatus.DateTime == nil {
		frq.RequestStatus.DateTime = &now
	}

	key := h.buildStoreKey(sfdi, mrid)
	if err := h.repo.SetWithOwner(key, &frq, ownerID); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("Location", "/frq/"+mrid)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETEFlowReservationRequestList(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// FlowReservationRequest resource handlers

func (h *Handler) GETFlowReservationRequest(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	mrid := req.PathValue("id1")
	key := h.buildStoreKey(sfdi, mrid)

	val, ok := h.repo.Get(key)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	frq, ok := val.(*sep.FlowReservationRequest)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, frq)
}

func (h *Handler) HEADFlowReservationRequest(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	mrid := req.PathValue("id1")
	key := h.buildStoreKey(sfdi, mrid)

	_, ok := h.repo.Get(key)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTFlowReservationRequest(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	mrid := req.PathValue("id1")
	var frq sep.FlowReservationRequest
	if err := xml.NewDecoder(req.Body).Decode(&frq); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	key := h.buildStoreKey(sfdi, mrid)
	if err := h.repo.SetWithOwner(key, &frq, fmt.Sprintf("%d", sfdi)); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) POSTFlowReservationRequest(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEFlowReservationRequest(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	mrid := req.PathValue("id1")
	key := h.buildStoreKey(sfdi, mrid)
	h.repo.Delete(key)

	w.WriteHeader(http.StatusNoContent)
}

// FlowReservationResponseList resource handlers

func (h *Handler) GETFlowReservationResponseList(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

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
			AllAttr:     uint32(len(responses)),
			ResultsAttr: uint32(len(responses)),
		},
		PollRateAttr:            sep.PollRate,
		FlowReservationResponse: responses,
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, list)
}

func (h *Handler) HEADFlowReservationResponseList(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_ = h.buildStoreKey(sfdi)

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTFlowReservationResponseList(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTFlowReservationResponseList(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var frp sep.FlowReservationResponse
	if err := xml.NewDecoder(req.Body).Decode(&frp); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	owner := fmt.Sprintf("%d", sfdi)
	id := "frp-" + strconv.Itoa(len(h.repo.GetByOwnerAndPrefix(owner, "frp:"))+1)
	if frp.Event != nil && frp.Event.RespondableSubscribableIdentifiedObject != nil &&
		frp.Event.RespondableSubscribableIdentifiedObject.MRID != nil &&
		frp.Event.RespondableSubscribableIdentifiedObject.MRID.HexBinary128 != nil &&
		*frp.Event.RespondableSubscribableIdentifiedObject.MRID.HexBinary128 != "" {
		id = *frp.Event.RespondableSubscribableIdentifiedObject.MRID.HexBinary128
	}

	if err := h.repo.SetWithOwner(h.buildResponseKey(sfdi, id), &frp, owner); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("Location", "/frp/"+id)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETEFlowReservationResponseList(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// FlowReservationResponse resource handlers

func (h *Handler) GETFlowReservationResponse(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	id := req.PathValue("id1")
	if id == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	val, ok := h.repo.Get(h.buildResponseKey(sfdi, id))
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	frp, ok := val.(*sep.FlowReservationResponse)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, frp)
}

func (h *Handler) HEADFlowReservationResponse(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	id := req.PathValue("id1")
	if id == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, ok := h.repo.Get(h.buildResponseKey(sfdi, id)); !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTFlowReservationResponse(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTFlowReservationResponse(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEFlowReservationResponse(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sfdi, err := h.getSFDI(lfdi)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	id := req.PathValue("id1")
	if id == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	key := h.buildResponseKey(sfdi, id)
	val, ok := h.repo.Get(key)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	h.repo.Delete(key)

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	if frp, ok := val.(*sep.FlowReservationResponse); ok {
		_ = sep.WriteXML(w, frp)
	}
}


