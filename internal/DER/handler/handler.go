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
	gob.Register(&sep.DERCurve{})
	gob.Register(&sep.DERControl{})
	gob.Register(&sep.DERProgram{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

func (h *Handler) GETDERProgramList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), "derp:")
	var programs []*sep.DERProgram
	for _, entry := range entries {
		if p, ok := entry.Value.(*sep.DERProgram); ok {
			programs = append(programs, p)
		}
	}
	if len(programs) == 0 {
		primacy := sep.PrimacyType(1)
		mrid := sep.NormalizeMRID("derp-1")
		programs = append(programs, &sep.DERProgram{
			SubscribableIdentifiedObject: &sep.SubscribableIdentifiedObject{
				SubscribableResource: &sep.SubscribableResource{
					Resource: &sep.Resource{HrefAttr: "/derp/1"},
				},
				MRID:        &sep.MRIDType{HexBinary128: &mrid},
				Description: "Default EGoT DER Program",
			},
			Primacy:               &primacy,
			DefaultDERControlLink: &sep.DefaultDERControlLink{Link: &sep.Link{HrefAttr: "/derp/1/dderc"}},
			DERControlListLink:    &sep.DERControlListLink{ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/derp/1/derc"}}},
			DERCurveListLink:      &sep.DERCurveListLink{ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/derp/1/dc"}}},
		})
	}

	list := &sep.DERProgramList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/derp"},
			},
		},
		PollRateAttr: sep.PollRate,
		DERProgram:   programs,
	}

	sep.WriteList(w, req, list, &list.DERProgram)
}

func (h *Handler) POSTDERProgramList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.DERProgram{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) listDERControlsForOwner(sfdi sep.SFDIType) []*sep.DERControl {
	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), "derc:")
	controls := make([]*sep.DERControl, 0, len(entries))
	for _, entry := range entries {
		if ctrl, ok := entry.Value.(*sep.DERControl); ok {
			controls = append(controls, ctrl)
		}
	}
	return controls
}

func (h *Handler) GETActiveDERControlList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	progID := req.PathValue("id1")
	if progID == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	controls := h.listDERControlsForOwner(sfdi)
	list := &sep.DERControlList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/derp/" + progID + "/actderc"},
			},
		},
		DERControl: controls,
	}

	sep.WriteList(w, req, list, &list.DERControl)
}

func (h *Handler) GETDERControlList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	progID := req.PathValue("id1")
	if progID == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	controls := h.listDERControlsForOwner(sfdi)
	list := &sep.DERControlList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/derp/" + progID + "/derc"},
			},
		},
		DERControl: controls,
	}

	sep.WriteList(w, req, list, &list.DERControl)
}

func (h *Handler) POSTDERControlList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	progID := req.PathValue("id1")
	if progID == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	var ctrl sep.DERControl
	if err := sep.DecodeXML(req.Body, &ctrl); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	owner := fmt.Sprintf("%d", sfdi)
	if ctrl.DERControlBase == nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	id := sep.EnsureEventID(&ctrl.RandomizableEvent)
	key := fmt.Sprintf("derc:%d:%s", sfdi, id)
	if err := h.repo.SetWithOwner(key, &ctrl, owner); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", "/derp/"+progID+"/derc/"+id)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETDERControl(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("derc:%d:%s", identity.From(req).SFDI, req.PathValue("id2"))
	val, ok := h.repo.Get(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	item, ok := val.(*sep.DERControl)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}
	_ = sep.WriteXML(w, item)
}

func (h *Handler) DELETEDERControl(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("derc:%d:%s", identity.From(req).SFDI, req.PathValue("id2"))
	if !h.repo.HasKey(key) {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) GETDERCurveList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	results := h.repo.GetByOwner(fmt.Sprintf("%d", sfdi))
	var curves []*sep.DERCurve
	for _, res := range results {
		if curve, ok := res.(*sep.DERCurve); ok {
			curves = append(curves, curve)
		}
	}
	if len(curves) == 0 {
		for _, entry := range h.repo.GetByPrefix("global:dc:") {
			if curve, ok := entry.Value.(*sep.DERCurve); ok {
				curves = append(curves, curve)
			}
		}
	}

	list := &sep.DERCurveList{
		List: &sep.List{
			Resource: &sep.Resource{HrefAttr: "/derp/" + req.PathValue("id1") + "/dc"},
		},
		DERCurve: curves,
	}

	sep.WriteList(w, req, list, &list.DERCurve)
}

func (h *Handler) POSTDERCurveList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	var curve sep.DERCurve
	if err := sep.DecodeXML(req.Body, &curve); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	if curve.CurveType == nil || *curve.CurveType > 14 || len(curve.CurveData) < 1 || len(curve.CurveData) > 10 || curve.YRefType == nil || curve.CreationTime == nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	if curve.IdentifiedObject == nil {
		curve.IdentifiedObject = &sep.IdentifiedObject{}
	}

	mrid := sep.NewID()
	if curve.MRID != nil && curve.MRID.HexBinary128 != nil {
		mrid = string(*curve.MRID.HexBinary128)
	} else {
		m := mrid
		curve.MRID = &sep.MRIDType{HexBinary128: &m}
	}

	key := fmt.Sprintf("curve:%d:%s", sfdi, mrid)
	if err := h.repo.SetWithOwner(key, &curve, fmt.Sprintf("%d", sfdi)); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", "/derp/"+req.PathValue("id1")+"/dc/"+mrid)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETDERCurve(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("curve:%d:%s", identity.From(req).SFDI, req.PathValue("id2"))
	val, ok := h.repo.Get(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	item, ok := val.(*sep.DERCurve)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}
	_ = sep.WriteXML(w, item)
}

func (h *Handler) DELETEDERCurve(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("curve:%d:%s", identity.From(req).SFDI, req.PathValue("id2"))
	if !h.repo.HasKey(key) {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) GETDERList(w http.ResponseWriter, req *http.Request) {
	der := &sep.DER{
		SubscribableResource: &sep.SubscribableResource{
			Resource: &sep.Resource{HrefAttr: "/der/1"},
		},
		AssociatedDERProgramListLink: &sep.AssociatedDERProgramListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/derp"}},
		},
		DERCapabilityLink: &sep.DERCapabilityLink{
			Link: &sep.Link{HrefAttr: "/der/1/dercap"},
		},
		DERSettingsLink: &sep.DERSettingsLink{
			Link: &sep.Link{HrefAttr: "/der/1/derg"},
		},
		DERStatusLink: &sep.DERStatusLink{
			Link: &sep.Link{HrefAttr: "/der/1/ders"},
		},
	}
	list := &sep.DERList{
		List: &sep.List{
			Resource: &sep.Resource{HrefAttr: "/der"},
		},
		PollRateAttr: sep.PollRate,
		DER:          []*sep.DER{der},
	}

	sep.WriteList(w, req, list, &list.DER)
}

func (h *Handler) POSTDERList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.DER{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTAssociatedDERProgramList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.DERProgram{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTDERComponentList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.DERComponent{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}
