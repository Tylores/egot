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

// PrepaymentList resource handlers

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
			AllAttr:     uint32(len(items)),
			ResultsAttr: uint32(len(items)),
		},
		PollRateAttr: sep.PollRate,
		Prepayment:   items,
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, list)
}

func (h *Handler) HEADPrepaymentList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTPrepaymentList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTPrepaymentList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("Location", "/ppy/"+fmt.Sprintf("%d", sfdi))
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETEPrepaymentList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// Prepayment resource handlers

func (h *Handler) GETPrepayment(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id1")
	if id == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var p *sep.Prepayment
	if val, ok := h.repo.Get(fmt.Sprintf("ppy:%s:acct", id)); ok {
		p, _ = val.(*sep.Prepayment)
	}

	if p == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, p)
}

func (h *Handler) HEADPrepayment(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTPrepayment(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTPrepayment(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEPrepayment(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, &sep.Prepayment{})
}

// AccountBalance resource handlers

func (h *Handler) GETAccountBalance(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id1")
	if id == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var ab *sep.AccountBalance
	if val, ok := h.repo.Get(fmt.Sprintf("ppy:%s:ab", id)); ok {
		ab, _ = val.(*sep.AccountBalance)
	}

	if ab == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, ab)
}

func (h *Handler) HEADAccountBalance(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTAccountBalance(w http.ResponseWriter, req *http.Request) {
	w.WriteHeader(http.StatusForbidden)
}

func (h *Handler) POSTAccountBalance(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEAccountBalance(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// PrepayOperationStatus resource handlers

func (h *Handler) GETPrepayOperationStatus(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.PrepayOperationStatus{})
}

func (h *Handler) HEADPrepayOperationStatus(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTPrepayOperationStatus(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) POSTPrepayOperationStatus(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEPrepayOperationStatus(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// ActiveSupplyInterruptionOverrideList resource handlers

func (h *Handler) GETActiveSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.SupplyInterruptionOverrideList{})
}

func (h *Handler) HEADActiveSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTActiveSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTActiveSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEActiveSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// SupplyInterruptionOverrideList resource handlers

func (h *Handler) GETSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.SupplyInterruptionOverrideList{})
}

func (h *Handler) HEADSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTSupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("location", "/ppy/{id1}/si/"+fmt.Sprintf("%d", sfdi))
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETESupplyInterruptionOverrideList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// SupplyInterruptionOverride resource handlers

func (h *Handler) GETSupplyInterruptionOverride(w http.ResponseWriter, req *http.Request) {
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
	sep.WriteXML(w, &sep.SupplyInterruptionOverride{})
}

func (h *Handler) HEADSupplyInterruptionOverride(w http.ResponseWriter, req *http.Request) {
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

func (h *Handler) PUTSupplyInterruptionOverride(w http.ResponseWriter, req *http.Request) {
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

func (h *Handler) POSTSupplyInterruptionOverride(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETESupplyInterruptionOverride(w http.ResponseWriter, req *http.Request) {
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
	sep.WriteXML(w, &sep.SupplyInterruptionOverride{})
}

// CreditRegisterList resource handlers

func (h *Handler) GETCreditRegisterList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id := req.PathValue("id1")
	if id == "" {
		w.WriteHeader(http.StatusBadRequest)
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
			Resource:    &sep.Resource{HrefAttr: "/ppy/" + id + "/cr"},
			AllAttr:     uint32(len(regs)),
			ResultsAttr: uint32(len(regs)),
		},
		CreditRegister: regs,
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, list)
}

func (h *Handler) HEADCreditRegisterList(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTCreditRegisterList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTCreditRegisterList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("location", "/ppy/{id1}/cr/"+fmt.Sprintf("%d", sfdi))
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETECreditRegisterList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// CreditRegister resource handlers

func (h *Handler) GETCreditRegister(w http.ResponseWriter, req *http.Request) {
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
	sep.WriteXML(w, &sep.CreditRegister{})
}

func (h *Handler) HEADCreditRegister(w http.ResponseWriter, req *http.Request) {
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

func (h *Handler) PUTCreditRegister(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTCreditRegister(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETECreditRegister(w http.ResponseWriter, req *http.Request) {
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
	sep.WriteXML(w, &sep.CreditRegister{})
}
