package handler

import (
	"bytes"
	"encoding/gob"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.MirrorUsagePoint{})
	gob.Register(&sep.MirrorMeterReading{})
}

type Handler struct {
	repo *store.Store
	reg  *registry.Registry
}

func NewHandler(repo *store.Store, reg *registry.Registry) *Handler {
	return &Handler{repo, reg}
}

// getLFDI extracts and validates LFDI from certificate against the registry.
func (h *Handler) getLFDI(req *http.Request) (string, error) {
	if req.TLS == nil || len(req.TLS.PeerCertificates) == 0 {
		return "", fmt.Errorf("mTLS certificate required")
	}
	cert := req.TLS.PeerCertificates[0]
	lfdi := sep.ComputeLFDI(cert.Raw)

	if !h.reg.IsAuthorized(lfdi) {
		return "", fmt.Errorf("device %s not authorized", lfdi)
	}

	return lfdi, nil
}

// getSFDI extracts SFDI from LFDI.
func (h *Handler) getSFDI(lfdi string) (sep.SFDIType, error) {
	return sep.ToSFDI(lfdi)
}

// buildStoreKey builds a namespaced store key for MUP records.
func (h *Handler) buildStoreKey(sfdi sep.SFDIType, id ...string) string {
	key := fmt.Sprintf("mup:%d", sfdi)
	if len(id) > 0 && id[0] != "" {
		key = fmt.Sprintf("mup:%d:%s", sfdi, id[0])
	}
	return key
}

func (h *Handler) ownerID(sfdi sep.SFDIType) string {
	return fmt.Sprintf("%d", sfdi)
}

// MirrorUsagePointList resource handlers

func (h *Handler) GETMirrorUsagePointList(w http.ResponseWriter, req *http.Request) {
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

	entries := h.repo.GetByOwnerAndPrefix(h.ownerID(sfdi), "mup:")
	mups := make([]*sep.MirrorUsagePoint, 0, len(entries))
	for _, entry := range entries {
		if mup, ok := entry.Value.(*sep.MirrorUsagePoint); ok {
			mups = append(mups, mup)
		}
	}

	list := &sep.MirrorUsagePointList{
		SubscribableList: &sep.SubscribableList{
			SubscribableResource: &sep.SubscribableResource{
				Resource: &sep.Resource{HrefAttr: "/mup"},
			},
			AllAttr:     uint32(len(mups)),
			ResultsAttr: uint32(len(mups)),
		},
		PollRateAttr:     sep.PollRate,
		MirrorUsagePoint: mups,
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, list)
}

func (h *Handler) HEADMirrorUsagePointList(w http.ResponseWriter, req *http.Request) {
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

func (h *Handler) PUTMirrorUsagePointList(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTMirrorUsagePointList(w http.ResponseWriter, req *http.Request) {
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

	var mup sep.MirrorUsagePoint
	body, err := io.ReadAll(req.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := xml.Unmarshal(body, &mup); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}

	owner := h.ownerID(sfdi)
	id := ""
	if mup.UsagePointBase != nil && mup.UsagePointBase.IdentifiedObject != nil &&
		mup.UsagePointBase.IdentifiedObject.MRID != nil && mup.UsagePointBase.IdentifiedObject.MRID.HexBinary128 != nil &&
		*mup.UsagePointBase.IdentifiedObject.MRID.HexBinary128 != "" {
		id = *mup.UsagePointBase.IdentifiedObject.MRID.HexBinary128
	} else {
		existing := h.repo.GetByOwnerAndPrefix(owner, "mup:")
		id = strconv.Itoa(len(existing) + 1)
	}

	if mup.DeviceLFDI == "" {
		mup.DeviceLFDI = lfdi
	}
	if mup.UsagePointBase == nil {
		mup.UsagePointBase = &sep.UsagePointBase{}
	}
	if mup.UsagePointBase.IdentifiedObject == nil {
		mup.UsagePointBase.IdentifiedObject = &sep.IdentifiedObject{}
	}
	if mup.UsagePointBase.IdentifiedObject.Resource == nil {
		mup.UsagePointBase.IdentifiedObject.Resource = &sep.Resource{}
	}
	mup.UsagePointBase.IdentifiedObject.Resource.HrefAttr = "/mup/" + id
	normMRID := sep.NormalizeMRID(id)
	mup.UsagePointBase.IdentifiedObject.MRID = &sep.MRIDType{HexBinary128: &normMRID}
	if mup.UsagePointBase.RoleFlags == nil || *mup.UsagePointBase.RoleFlags == "" {
		rf := sep.RoleFlagsType("00")
		mup.UsagePointBase.RoleFlags = &rf
	}

	key := h.buildStoreKey(sfdi, id)
	if err := h.repo.SetWithOwner(key, &mup, owner); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("Location", "/mup/"+id)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETEMirrorUsagePointList(w http.ResponseWriter, req *http.Request) {
	_, err := h.getLFDI(req)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// MirrorUsagePoint resource handlers

func (h *Handler) GETMirrorUsagePoint(w http.ResponseWriter, req *http.Request) {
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

	val, ok := h.repo.Get(h.buildStoreKey(sfdi, id))
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	mup, ok := val.(*sep.MirrorUsagePoint)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, mup)
}

func (h *Handler) HEADMirrorUsagePoint(w http.ResponseWriter, req *http.Request) {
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
	if _, ok := h.repo.Get(h.buildStoreKey(sfdi, id)); !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTMirrorUsagePoint(w http.ResponseWriter, req *http.Request) {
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

	var mup sep.MirrorUsagePoint
	if err := xml.NewDecoder(req.Body).Decode(&mup); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if mup.DeviceLFDI == "" {
		mup.DeviceLFDI = lfdi
	}
	if mup.UsagePointBase == nil {
		mup.UsagePointBase = &sep.UsagePointBase{}
	}
	if mup.UsagePointBase.IdentifiedObject == nil {
		mup.UsagePointBase.IdentifiedObject = &sep.IdentifiedObject{}
	}
	if mup.UsagePointBase.IdentifiedObject.Resource == nil {
		mup.UsagePointBase.IdentifiedObject.Resource = &sep.Resource{}
	}
	mup.UsagePointBase.IdentifiedObject.Resource.HrefAttr = "/mup/" + id

	if err := h.repo.SetWithOwner(h.buildStoreKey(sfdi, id), &mup, h.ownerID(sfdi)); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

// POSTMirrorUsagePoint appends MirrorMeterReading(s) to the MirrorUsagePoint at /mup/{id1}
// and persists the updated resource in SQLite. Accepts MirrorMeterReading,
// MirrorMeterReadingList, or MirrorUsagePoint XML payloads per IEEE 2030.5 §10.11.
func (h *Handler) POSTMirrorUsagePoint(w http.ResponseWriter, req *http.Request) {
	h.appendMeterReadings(w, req)
}

// GETMirrorMeterReadingList returns the MirrorMeterReadingList for /mup/{id1}/mr.
func (h *Handler) GETMirrorMeterReadingList(w http.ResponseWriter, req *http.Request) {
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

	val, ok := h.repo.Get(h.buildStoreKey(sfdi, id))
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	mup, ok := val.(*sep.MirrorUsagePoint)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	list := &sep.MirrorMeterReadingList{
		List: &sep.List{
			Resource:    &sep.Resource{HrefAttr: "/mup/" + id + "/mr"},
			AllAttr:     uint32(len(mup.MirrorMeterReading)),
			ResultsAttr: uint32(len(mup.MirrorMeterReading)),
		},
		MirrorMeterReading: mup.MirrorMeterReading,
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, list)
}

// POSTMirrorMeterReadingList appends MirrorMeterReading(s) posted to /mup/{id1}/mr.
func (h *Handler) POSTMirrorMeterReadingList(w http.ResponseWriter, req *http.Request) {
	h.appendMeterReadings(w, req)
}

func (h *Handler) appendMeterReadings(w http.ResponseWriter, req *http.Request) {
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

	body, err := io.ReadAll(req.Body)
	if err != nil || len(bytes.TrimSpace(body)) == 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Inspect the root XML element name so we decode MirrorMeterReading,
	// MirrorMeterReadingList, or MirrorUsagePoint unambiguously.
	dec := xml.NewDecoder(bytes.NewReader(body))
	var rootName string
	for {
		tok, tokErr := dec.Token()
		if tokErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if se, ok := tok.(xml.StartElement); ok {
			rootName = se.Name.Local
			break
		}
	}

	var incoming []*sep.MirrorMeterReading
	switch rootName {
	case "MirrorMeterReading":
		var mmr sep.MirrorMeterReading
		if err := xml.Unmarshal(body, &mmr); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		incoming = append(incoming, &mmr)
	case "MirrorMeterReadingList":
		var list sep.MirrorMeterReadingList
		if err := xml.Unmarshal(body, &list); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		incoming = append(incoming, list.MirrorMeterReading...)
	case "MirrorUsagePoint":
		var mupPayload sep.MirrorUsagePoint
		if err := xml.Unmarshal(body, &mupPayload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		incoming = append(incoming, mupPayload.MirrorMeterReading...)
	default:
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	key := h.buildStoreKey(sfdi, id)
	var mup *sep.MirrorUsagePoint
	if existingVal, ok := h.repo.Get(key); ok {
		if existingMUP, ok := existingVal.(*sep.MirrorUsagePoint); ok {
			mup = existingMUP
		}
	}
	if mup == nil {
		m := sep.NormalizeMRID(id)
		rf := sep.RoleFlagsType("00")
		mup = &sep.MirrorUsagePoint{
			UsagePointBase: &sep.UsagePointBase{
				IdentifiedObject: &sep.IdentifiedObject{
					Resource: &sep.Resource{HrefAttr: "/mup/" + id},
					MRID:     &sep.MRIDType{HexBinary128: &m},
				},
				RoleFlags:           &rf,
				ServiceCategoryKind: sep.ServiceKind(0),
			},
			DeviceLFDI: lfdi,
		}
	}

	baseIdx := len(mup.MirrorMeterReading)
	for i, mmr := range incoming {
		if mmr == nil {
			continue
		}
		if mmr.MeterReadingBase == nil {
			mmr.MeterReadingBase = &sep.MeterReadingBase{}
		}
		if mmr.MeterReadingBase.IdentifiedObject == nil {
			mmr.MeterReadingBase.IdentifiedObject = &sep.IdentifiedObject{}
		}
		var rawMRID string
		if mmr.MeterReadingBase.IdentifiedObject.MRID != nil && mmr.MeterReadingBase.IdentifiedObject.MRID.HexBinary128 != nil {
			rawMRID = *mmr.MeterReadingBase.IdentifiedObject.MRID.HexBinary128
		}
		if rawMRID == "" {
			rawMRID = fmt.Sprintf("%s-mr-%d", id, baseIdx+i+1)
		}
		norm := sep.NormalizeMRID(rawMRID)
		mmr.MeterReadingBase.IdentifiedObject.MRID = &sep.MRIDType{HexBinary128: &norm}
	}

	mup.MirrorMeterReading = append(mup.MirrorMeterReading, incoming...)

	if err := h.repo.SetWithOwner(key, mup, h.ownerID(sfdi)); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("Location", fmt.Sprintf("/mup/%s/mr", id))
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETEMirrorUsagePoint(w http.ResponseWriter, req *http.Request) {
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

	key := h.buildStoreKey(sfdi, id)
	val, ok := h.repo.Get(key)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	h.repo.Delete(key)

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	if mup, ok := val.(*sep.MirrorUsagePoint); ok {
		_ = sep.WriteXML(w, mup)
	}
}
