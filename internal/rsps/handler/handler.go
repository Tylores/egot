package handler

import (
	"encoding/gob"
	"fmt"
	"net/http"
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

func (h *Handler) POSTResponseSetList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.ResponseSet{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETResponseList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	rspsID := req.PathValue("id1")
	if rspsID == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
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
			Resource: &sep.Resource{HrefAttr: "/rsps/" + rspsID + "/rsp"},
		},
		Response: responses,
	}

	sep.WriteList(w, req, list, &list.Response)
}

func (h *Handler) POSTResponseList(w http.ResponseWriter, req *http.Request) {
	device := identity.From(req)
	lfdi, sfdi := device.LFDI, device.SFDI
	rspsID := req.PathValue("id1")
	if rspsID == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	var resp sep.Response
	if err := sep.DecodeXML(req.Body, &resp); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	if resp.EndDeviceLFDI != "" && !strings.EqualFold(string(resp.EndDeviceLFDI), lfdi) {
		sep.WriteError(w, http.StatusForbidden, 0)
		return
	}
	if resp.Subject == nil {
		sep.WriteError(w, http.StatusBadRequest, 1)
		return
	}
	resp.EndDeviceLFDI = sep.HexBinary160(lfdi)

	owner := fmt.Sprintf("%d", sfdi)
	id := sep.NewID()
	if resp.Resource == nil {
		resp.Resource = &sep.Resource{}
	}
	resp.Resource.HrefAttr = "/rsps/" + rspsID + "/rsp/" + id

	if err := h.repo.SetWithOwner(fmt.Sprintf("rsp:%s:%d:%s", rspsID, sfdi, id), &resp, owner); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", "/rsps/"+rspsID+"/rsp/"+id)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETResponse(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("rsp:%s:%d:%s", req.PathValue("id1"), identity.From(req).SFDI, req.PathValue("id2"))
	val, ok := h.repo.Get(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	item, ok := val.(*sep.Response)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}
	_ = sep.WriteXML(w, item)
}

func (h *Handler) DELETEResponse(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("rsp:%s:%d:%s", req.PathValue("id1"), identity.From(req).SFDI, req.PathValue("id2"))
	if !h.repo.HasKey(key) {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)
	w.WriteHeader(http.StatusNoContent)
}
