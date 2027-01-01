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
	gob.Register(&sep.Prepayment{})
	gob.Register(&sep.AccountBalance{})
	gob.Register(&sep.CreditRegister{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

func (h *Handler) GETPrepaymentList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), "ppy:")
	var items []*sep.Prepayment
	for _, entry := range entries {
		if p, ok := entry.Value.(*sep.Prepayment); ok {
			items = append(items, p)
		}
	}

	list := &sep.PrepaymentList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/ppy"},
			},
		},
		PollRateAttr: sep.PollRate,
		Prepayment:   items,
	}

	sep.WriteList(w, req, list, &list.Prepayment)
}

func (h *Handler) POSTPrepaymentList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.Prepayment{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("%s/%d", req.URL.EscapedPath(), identity.From(req).SFDI))
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETPrepayment(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id1")
	if id == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	var p *sep.Prepayment
	if val, ok := h.repo.Get(fmt.Sprintf("ppy:%s:acct", id)); ok {
		p, _ = val.(*sep.Prepayment)
	}

	if p == nil {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}

	_ = sep.WriteXML(w, p)
}

func (h *Handler) GETAccountBalance(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id1")
	if id == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	var ab *sep.AccountBalance
	if val, ok := h.repo.Get(fmt.Sprintf("ppy:%s:ab", id)); ok {
		ab, _ = val.(*sep.AccountBalance)
	}

	if ab == nil {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}

	_ = sep.WriteXML(w, ab)
}

func (h *Handler) PUTAccountBalance(w http.ResponseWriter, req *http.Request) {
	sep.WriteError(w, http.StatusForbidden, 0)
}

func (h *Handler) POSTSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.SupplyInterruptionOverride{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETCreditRegisterList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id := req.PathValue("id1")
	if id == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), fmt.Sprintf("ppy:%d:cr:", sfdi))
	var regs []*sep.CreditRegister
	for _, entry := range entries {
		if cr, ok := entry.Value.(*sep.CreditRegister); ok {
			regs = append(regs, cr)
		}
	}

	list := &sep.CreditRegisterList{
		List: &sep.List{
			Resource: &sep.Resource{HrefAttr: "/ppy/" + id + "/cr"},
		},
		CreditRegister: regs,
	}

	sep.WriteList(w, req, list, &list.CreditRegister)
}

func (h *Handler) POSTCreditRegisterList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.CreditRegister{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}
