package handler

import (
	"encoding/gob"
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.Response{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

// ResponseSetList resource handlers

func (h *Handler) GETResponseSetList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.ResponseSetList{})
}

func (h *Handler) HEADResponseSetList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTResponseSetList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTResponseSetList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("location", "/rsps/"+fmt.Sprintf("%d", sfdi))
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETEResponseSetList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// ResponseSet resource handlers

func (h *Handler) GETResponseSet(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.ResponseSet{})
}

func (h *Handler) HEADResponseSet(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTResponseSet(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTResponseSet(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEResponseSet(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.ResponseSet{})
}

// ResponseList resource handlers

func (h *Handler) GETResponseList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	rspsID := req.PathValue("id1")
	if rspsID == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), "rsp:"+rspsID+":")
	var responses []*sep.Response
	for _, entry := range entries {
		if r, ok := entry.Value.(*sep.Response); ok {
			responses = append(responses, r)
		}
	}

	list := &sep.ResponseList{
		List: &sep.List{
			Resource:    &sep.Resource{HrefAttr: "/rsps/" + rspsID + "/rsp"},
			AllAttr:     uint32(len(responses)),
			ResultsAttr: uint32(len(responses)),
		},
		Response: responses,
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, list)
}

func (h *Handler) HEADResponseList(w http.ResponseWriter, req *http.Request) {
	if req.PathValue("id1") == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTResponseList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTResponseList(w http.ResponseWriter, req *http.Request) {
	device := identity.From(req)
	lfdi, sfdi := device.LFDI, device.SFDI
	rspsID := req.PathValue("id1")
	if rspsID == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var resp sep.Response
	if err := xml.NewDecoder(req.Body).Decode(&resp); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if resp.EndDeviceLFDI != "" && !strings.EqualFold(resp.EndDeviceLFDI, lfdi) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	resp.EndDeviceLFDI = lfdi

	owner := fmt.Sprintf("%d", sfdi)
	existing := h.repo.GetByOwnerAndPrefix(owner, "rsp:"+rspsID+":")
	id := strconv.Itoa(len(existing) + 1)
	if resp.Resource == nil {
		resp.Resource = &sep.Resource{}
	}
	resp.Resource.HrefAttr = "/rsps/" + rspsID + "/rsp/" + id

	if err := h.repo.SetWithOwner(fmt.Sprintf("rsp:%s:%d:%s", rspsID, sfdi, id), &resp, owner); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("Location", "/rsps/"+rspsID+"/rsp/"+id)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETEResponseList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// Response resource handlers

func (h *Handler) GETResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.Response{})
}

func (h *Handler) HEADResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.Response{})
}

// PriceResponse resource handlers

func (h *Handler) GETPriceResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.PriceResponse{})
}

func (h *Handler) HEADPriceResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTPriceResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTPriceResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEPriceResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.PriceResponse{})
}

// TextResponse resource handlers

func (h *Handler) GETTextResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.TextResponse{})
}

func (h *Handler) HEADTextResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTTextResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTTextResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETETextResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.TextResponse{})
}

// DefaultDERControlResponse resource handlers

func (h *Handler) GETDefaultDERControlResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.DefaultDERControlResponse{})
}

func (h *Handler) HEADDefaultDERControlResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTDefaultDERControlResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTDefaultDERControlResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEDefaultDERControlResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.DefaultDERControlResponse{})
}

// DERControlResponse resource handlers

func (h *Handler) GETDERControlResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.DERControlResponse{})
}

func (h *Handler) HEADDERControlResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTDERControlResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTDERControlResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEDERControlResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.DERControlResponse{})
}

// FlowReservationResponseResponse resource handlers

func (h *Handler) GETFlowReservationResponseResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.FlowReservationResponseResponse{})
}

func (h *Handler) HEADFlowReservationResponseResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTFlowReservationResponseResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTFlowReservationResponseResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEFlowReservationResponseResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.FlowReservationResponseResponse{})
}

// DrResponse resource handlers

func (h *Handler) GETDrResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.DrResponse{})
}

func (h *Handler) HEADDrResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTDrResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTDrResponse(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEDrResponse(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.PathValue("id2")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.DrResponse{})
}
