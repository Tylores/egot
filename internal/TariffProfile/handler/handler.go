package handler

import (
	"encoding/gob"
	"fmt"
	"net/http"

	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.TariffProfile{})
	gob.Register(&sep.ConsumptionTariffInterval{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

// DefaultTariffProfile returns the default IEEE 2030.5 grid-service tariff profile ($0.150/kWh USD).
func DefaultTariffProfile() *sep.TariffProfile {
	mrid := sep.NormalizeMRID("tp-1")
	currency := sep.CurrencyCode(840) // USD (ISO 4217)
	mult := sep.PowerOfTenMultiplierType(-3)
	primacy := sep.PrimacyType(1)
	return &sep.TariffProfile{
		IdentifiedObject: &sep.IdentifiedObject{
			Resource:    &sep.Resource{HrefAttr: "/tp/1"},
			MRID:        &sep.MRIDType{HexBinary128: &mrid},
			Description: "EGoT Default Tariff ($0.15/kWh)",
		},
		Currency:                  &currency,
		PricePowerOfTenMultiplier: &mult,
		Primacy:                   &primacy,
		RateCode:                  "EGOT-GRID-SVC",
		RateComponentListLink: &sep.RateComponentListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/tp/1/rc"}},
		},
		ServiceCategoryKind: sep.ServiceKind(0), // Electricity
	}
}

// DefaultConsumptionTariffInterval returns the default rate tier (150 * 10^-3 USD = $0.150/kWh).
func DefaultConsumptionTariffInterval() *sep.ConsumptionTariffInterval {
	return &sep.ConsumptionTariffInterval{
		Resource:         &sep.Resource{HrefAttr: "/tp/1/rc/1/tti/1/cti/1"},
		ConsumptionBlock: new(sep.ConsumptionBlockType), Price: 150,
		StartValue: 0,
	}
}

func (h *Handler) GETTariffProfileList(w http.ResponseWriter, req *http.Request) {
	entries := h.repo.GetByPrefix("tp:")
	var profiles []*sep.TariffProfile
	for _, entry := range entries {
		if tp, ok := entry.Value.(*sep.TariffProfile); ok {
			profiles = append(profiles, tp)
		}
	}
	if len(profiles) == 0 {
		profiles = append(profiles, DefaultTariffProfile())
	}

	list := &sep.TariffProfileList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/tp"},
			},
		},
		PollRateAttr:  sep.PollRate,
		TariffProfile: profiles,
	}

	sep.WriteList(w, req, list, &list.TariffProfile)
}

func (h *Handler) POSTTariffProfileList(w http.ResponseWriter, req *http.Request) {
	sep.WriteError(w, http.StatusForbidden, 0)
}

func (h *Handler) GETTariffProfile(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id1")
	if id == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	var tp *sep.TariffProfile
	if val, ok := h.repo.Get("tp:" + id); ok {
		tp, _ = val.(*sep.TariffProfile)
	}
	if tp == nil {
		if id == "1" {
			tp = DefaultTariffProfile()
		} else {
			sep.WriteError(w, http.StatusNotFound, 0)
			return
		}
	}

	_ = sep.WriteXML(w, tp)
}

func (h *Handler) GETConsumptionTariffIntervalList(w http.ResponseWriter, req *http.Request) {
	id1, id2, id3 := req.PathValue("id1"), req.PathValue("id2"), req.PathValue("id3")
	if id1 == "" || id2 == "" || id3 == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}

	prefix := fmt.Sprintf("tp:%s:rc:%s:tti:%s:cti:", id1, id2, id3)
	entries := h.repo.GetByPrefix(prefix)
	var ctis []*sep.ConsumptionTariffInterval
	for _, entry := range entries {
		if cti, ok := entry.Value.(*sep.ConsumptionTariffInterval); ok {
			if cti.ConsumptionBlock == nil {
				cti.ConsumptionBlock = new(sep.ConsumptionBlockType)
			}
			ctis = append(ctis, cti)
		}
	}
	if len(ctis) == 0 && id1 == "1" {
		ctis = append(ctis, DefaultConsumptionTariffInterval())
	}

	list := &sep.ConsumptionTariffIntervalList{
		List: &sep.List{
			Resource: &sep.Resource{HrefAttr: fmt.Sprintf("/tp/%s/rc/%s/tti/%s/cti", id1, id2, id3)},
		},
		ConsumptionTariffInterval: ctis,
	}

	sep.WriteList(w, req, list, &list.ConsumptionTariffInterval)
}

func (h *Handler) POSTConsumptionTariffIntervalList(w http.ResponseWriter, req *http.Request) {
	sep.WriteError(w, http.StatusForbidden, 0)
}
