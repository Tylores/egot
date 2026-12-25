package handler

import (
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"net/http"
	"time"

	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/cache"
	"github.com/Tylores/egot/sep"
)

type Handler struct {
	repo  *store.Store
	reg   *registry.Registry
	cache *cache.Cache
}

func NewHandler(repo *store.Store, reg *registry.Registry) *Handler {
	return &Handler{repo, reg, cache.New(5 * time.Minute)}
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

// DeviceCapability resource handlers

func (h *Handler) GETDeviceCapability(w http.ResponseWriter, req *http.Request) {
	lfdi, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	cacheKey := "dcap:" + lfdi
	if val, ok := h.cache.Get(cacheKey); ok {
		w.Header().Set("Content-Type", sep.ContentType)
		w.Header().Set("X-Cache", "HIT")
		w.WriteHeader(http.StatusOK)
		w.Write(val.([]byte))
		return
	}

	dcap := &sep.DeviceCapability{
		PollRateAttr: sep.PollRate,
		FunctionSetAssignmentsBase: &sep.FunctionSetAssignmentsBase{
			Resource: &sep.Resource{HrefAttr: "/dcap"},
			TimeLink: &sep.TimeLink{
				Link: &sep.Link{HrefAttr: "/tm"},
			},
			DemandResponseProgramListLink: &sep.DemandResponseProgramListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/dr"}},
			},
			DERProgramListLink: &sep.DERProgramListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/derp"}},
			},
			ResponseSetListLink: &sep.ResponseSetListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/rsps"}},
			},
			TariffProfileListLink: &sep.TariffProfileListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/tp"}},
			},
			CustomerAccountListLink: &sep.CustomerAccountListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/bill"}},
			},
			PrepaymentListLink: &sep.PrepaymentListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/ppy"}},
			},
		},
		EndDeviceListLink: &sep.EndDeviceListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/edev"}},
		},
		MirrorUsagePointListLink: &sep.MirrorUsagePointListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/mup"}},
		},
	}
	data, _ := xml.Marshal(dcap)
	h.cache.Set(cacheKey, data, 5*time.Minute)

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("X-Cache", "MISS")
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

func (h *Handler) HEADDeviceCapability(w http.ResponseWriter, req *http.Request) {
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

func (h *Handler) PUTDeviceCapability(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTDeviceCapability(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETEDeviceCapability(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}
