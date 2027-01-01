package handler

import (
	"encoding/gob"
	"fmt"
	"net/http"

	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.EndDeviceControl{})
	gob.Register(&sep.DemandResponseProgram{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

func (h *Handler) GETDemandResponseProgramList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	results := h.repo.GetByOwner(fmt.Sprintf("%d", sfdi))
	list := &sep.DemandResponseProgramList{
		SubscribableList: &sep.SubscribableList{},
	}
	for _, res := range results {
		if drp, ok := res.(*sep.DemandResponseProgram); ok {
			list.DemandResponseProgram = append(list.DemandResponseProgram, drp)
		}
	}

	sep.WriteList(w, req, list, &list.DemandResponseProgram)
}

func (h *Handler) POSTDemandResponseProgramList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	var drp sep.DemandResponseProgram
	if err := sep.DecodeXML(req.Body, &drp); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	if drp.Primacy == nil {
		drp.Primacy = new(sep.PrimacyType)
	}
	mrid := sep.NewID()
	if drp.IdentifiedObject != nil && drp.MRID != nil && drp.MRID.HexBinary128 != nil {
		mrid = string(*drp.MRID.HexBinary128)
	} else {
		if drp.IdentifiedObject == nil {
			drp.IdentifiedObject = &sep.IdentifiedObject{}
		}
		m := mrid
		drp.MRID = &sep.MRIDType{HexBinary128: &m}
	}

	key := fmt.Sprintf("drp:%d:%s", sfdi, mrid)
	if err := h.repo.SetWithOwner(key, &drp, fmt.Sprintf("%d", sfdi)); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", "/dr/"+mrid)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETDemandResponseProgram(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("drp:%d:%s", identity.From(req).SFDI, req.PathValue("id1"))
	val, ok := h.repo.Get(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	item, ok := val.(*sep.DemandResponseProgram)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}
	_ = sep.WriteXML(w, item)
}

func (h *Handler) DELETEDemandResponseProgram(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("drp:%d:%s", identity.From(req).SFDI, req.PathValue("id1"))
	if !h.repo.HasKey(key) {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) GETActiveEndDeviceControlList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	progID := req.PathValue("id1")
	if progID == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	results := h.repo.GetByOwner(fmt.Sprintf("%d", sfdi))
	var controls []*sep.EndDeviceControl
	for _, res := range results {
		if edc, ok := res.(*sep.EndDeviceControl); ok {
			controls = append(controls, edc)
		}
	}

	list := &sep.EndDeviceControlList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/dr/" + progID + "/actedc"},
			},
		},
		EndDeviceControl: controls,
	}

	sep.WriteList(w, req, list, &list.EndDeviceControl)
}

func (h *Handler) GETEndDeviceControlList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	results := h.repo.GetByOwner(fmt.Sprintf("%d", sfdi))
	list := &sep.EndDeviceControlList{
		SubscribableList: &sep.SubscribableList{},
	}
	for _, res := range results {
		if edc, ok := res.(*sep.EndDeviceControl); ok {
			list.EndDeviceControl = append(list.EndDeviceControl, edc)
		}
	}

	sep.WriteList(w, req, list, &list.EndDeviceControl)
}

func (h *Handler) POSTEndDeviceControlList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	var edc sep.EndDeviceControl
	if err := sep.DecodeXML(req.Body, &edc); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	if edc.DeviceCategory == nil {
		category := sep.DeviceCategoryType("00000000")
		edc.DeviceCategory = &category
	}
	mrid := sep.EnsureEventID(&edc.RandomizableEvent)
	key := fmt.Sprintf("edc:%d:%s", sfdi, mrid)
	if err := h.repo.SetWithOwner(key, &edc, fmt.Sprintf("%d", sfdi)); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", "/dr/"+req.PathValue("id1")+"/edc/"+mrid)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETEndDeviceControl(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("edc:%d:%s", identity.From(req).SFDI, req.PathValue("id2"))
	val, ok := h.repo.Get(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	item, ok := val.(*sep.EndDeviceControl)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}
	_ = sep.WriteXML(w, item)
}

func (h *Handler) DELETEEndDeviceControl(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("edc:%d:%s", identity.From(req).SFDI, req.PathValue("id2"))
	if !h.repo.HasKey(key) {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)
	w.WriteHeader(http.StatusNoContent)
}
