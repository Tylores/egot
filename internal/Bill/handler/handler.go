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
	gob.Register(&sep.CustomerAccount{})
	gob.Register(&sep.CustomerAgreement{})
	gob.Register(&sep.BillingPeriod{})
	gob.Register(&sep.HistoricalReading{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

func (h *Handler) GETCustomerAccountList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), "bill:")
	var accounts []*sep.CustomerAccount
	for _, entry := range entries {
		if acct, ok := entry.Value.(*sep.CustomerAccount); ok {
			accounts = append(accounts, acct)
		}
	}

	list := &sep.CustomerAccountList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/bill"},
			},
		},
		PollRateAttr:    sep.PollRate,
		CustomerAccount: accounts,
	}

	sep.WriteList(w, req, list, &list.CustomerAccount)
}

func (h *Handler) POSTCustomerAccountList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.CustomerAccount{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("%s/%d", req.URL.EscapedPath(), identity.From(req).SFDI))
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETCustomerAccount(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id1")
	if id == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	var acct *sep.CustomerAccount
	if val, ok := h.repo.Get(fmt.Sprintf("bill:%s:acct", id)); ok {
		acct, _ = val.(*sep.CustomerAccount)
	}

	if acct == nil {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}

	_ = sep.WriteXML(w, acct)
}

func (h *Handler) GETCustomerAgreementList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id := req.PathValue("id1")
	if id == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), fmt.Sprintf("bill:%d:ca:", sfdi))
	var agreements []*sep.CustomerAgreement
	for _, entry := range entries {
		if ca, ok := entry.Value.(*sep.CustomerAgreement); ok {
			agreements = append(agreements, ca)
		}
	}

	list := &sep.CustomerAgreementList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/bill/" + id + "/ca"},
			},
		},
		CustomerAgreement: agreements,
	}

	sep.WriteList(w, req, list, &list.CustomerAgreement)
}

func (h *Handler) POSTCustomerAgreementList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.CustomerAgreement{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETCustomerAgreement(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id1, id2 := req.PathValue("id1"), req.PathValue("id2")
	if id1 == "" || id2 == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	val, ok := h.repo.Get(fmt.Sprintf("bill:%d:ca:%s", sfdi, id2))
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	ca, ok := val.(*sep.CustomerAgreement)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	_ = sep.WriteXML(w, ca)
}

func (h *Handler) listBillingPeriods(sfdi sep.SFDIType, caID string) []*sep.BillingPeriod {
	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), fmt.Sprintf("bill:%d:ca:%s:bp:", sfdi, caID))
	var periods []*sep.BillingPeriod
	for _, entry := range entries {
		if bp, ok := entry.Value.(*sep.BillingPeriod); ok {
			periods = append(periods, bp)
		}
	}
	return periods
}

func (h *Handler) GETActiveBillingPeriodList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id1, id2 := req.PathValue("id1"), req.PathValue("id2")
	if id1 == "" || id2 == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	periods := h.listBillingPeriods(sfdi, id2)
	list := &sep.BillingPeriodList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: fmt.Sprintf("/bill/%s/ca/%s/actbp", id1, id2)},
			},
		},
		BillingPeriod: periods,
	}

	sep.WriteList(w, req, list, &list.BillingPeriod)
}

func (h *Handler) GETBillingPeriodList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id1, id2 := req.PathValue("id1"), req.PathValue("id2")
	if id1 == "" || id2 == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	periods := h.listBillingPeriods(sfdi, id2)
	list := &sep.BillingPeriodList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: fmt.Sprintf("/bill/%s/ca/%s/bp", id1, id2)},
			},
		},
		BillingPeriod: periods,
	}

	sep.WriteList(w, req, list, &list.BillingPeriod)
}

func (h *Handler) POSTBillingPeriodList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.BillingPeriod{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETBillingPeriod(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id1, id2, id3 := req.PathValue("id1"), req.PathValue("id2"), req.PathValue("id3")
	if id1 == "" || id2 == "" || id3 == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	val, ok := h.repo.Get(fmt.Sprintf("bill:%d:ca:%s:bp:%s", sfdi, id2, id3))
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	bp, ok := val.(*sep.BillingPeriod)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	_ = sep.WriteXML(w, bp)
}

func (h *Handler) POSTProjectionReadingList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.ProjectionReading{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) POSTTargetReadingList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.TargetReading{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETHistoricalReadingList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id1, id2 := req.PathValue("id1"), req.PathValue("id2")
	if id1 == "" || id2 == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), fmt.Sprintf("bill:%d:ca:%s:ver:", sfdi, id2))
	var readings []*sep.HistoricalReading
	for _, entry := range entries {
		if hr, ok := entry.Value.(*sep.HistoricalReading); ok {
			readings = append(readings, hr)
		}
	}

	list := &sep.HistoricalReadingList{
		List: &sep.List{
			Resource: &sep.Resource{HrefAttr: fmt.Sprintf("/bill/%s/ca/%s/ver", id1, id2)},
		},
		HistoricalReading: readings,
	}

	sep.WriteList(w, req, list, &list.HistoricalReading)
}

func (h *Handler) POSTHistoricalReadingList(w http.ResponseWriter, req *http.Request) {
	if err := sep.DecodeXML(req.Body, &sep.HistoricalReading{}); err != nil {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	w.Header().Set("Location", req.URL.EscapedPath()+"/"+sep.NewID())
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETHistoricalReading(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI
	id1, id2, id3 := req.PathValue("id1"), req.PathValue("id2"), req.PathValue("id3")
	if id1 == "" || id2 == "" || id3 == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	val, ok := h.repo.Get(fmt.Sprintf("bill:%d:ca:%s:ver:%s", sfdi, id2, id3))
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	hr, ok := val.(*sep.HistoricalReading)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	_ = sep.WriteXML(w, hr)
}
