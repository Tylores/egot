package handler

import (
	"bytes"
	"encoding/gob"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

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

func mupIDFromStoreKey(key string) string {
	// Key format: "mup:<sfdi>:<id>"
	parts := strings.SplitN(key, ":", 3)
	if len(parts) == 3 {
		return parts[2]
	}
	return ""
}

func attachReadings(header *sep.MirrorUsagePoint, rows []store.MUPReadingRow) *sep.MirrorUsagePoint {
	clone := *header
	if len(rows) > 0 {
		clone.MirrorMeterReading = store.ReconstructMirrorMeterReadings(rows)
	}
	return &clone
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

	owner := h.ownerID(sfdi)
	entries, err := h.repo.GetByOwnerAndPrefixWithError(owner, "mup:")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	rowsByMUP, err := h.repo.GetMUPReadingsByOwner(owner)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	mups := make([]*sep.MirrorUsagePoint, 0, len(entries))
	for _, entry := range entries {
		if mup, ok := entry.Value.(*sep.MirrorUsagePoint); ok {
			mupID := mupIDFromStoreKey(entry.Key)
			mups = append(mups, attachReadings(mup, rowsByMUP[mupID]))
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
		existing, err := h.repo.GetByOwnerAndPrefixWithError(owner, "mup:")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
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

	// Offload any inline readings into mup_readings and keep only
	// the lightweight MirrorUsagePoint header in kv.
	inlineReadings := mup.MirrorMeterReading
	mup.MirrorMeterReading = nil

	key := h.buildStoreKey(sfdi, id)
	if err := h.repo.SetWithOwner(key, &mup, owner); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if len(inlineReadings) > 0 {
		rows := store.ExtractMUPReadingRows(owner, id, inlineReadings)
		if err := h.repo.AppendMUPReadings(req.Context(), rows); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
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

	rows, err := h.repo.GetMUPReadings(h.ownerID(sfdi), id)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, attachReadings(mup, rows))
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
	if !h.repo.HasKey(h.buildStoreKey(sfdi, id)) {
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
	if mup.UsagePointBase.RoleFlags == nil || *mup.UsagePointBase.RoleFlags == "" {
		rf := sep.RoleFlagsType("00")
		mup.UsagePointBase.RoleFlags = &rf
	}

	owner := h.ownerID(sfdi)
	inlineReadings := mup.MirrorMeterReading
	mup.MirrorMeterReading = nil

	if err := h.repo.SetWithOwner(h.buildStoreKey(sfdi, id), &mup, owner); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if len(inlineReadings) > 0 {
		rows := store.ExtractMUPReadingRows(owner, id, inlineReadings)
		if err := h.repo.AppendMUPReadings(req.Context(), rows); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

// POSTMirrorUsagePoint appends MirrorMeterReading(s) to the MirrorUsagePoint at /mup/{id1}
// via the batched mup_readings table. Accepts MirrorMeterReading,
// MirrorMeterReadingList, or MirrorUsagePoint XML payloads per IEEE 2030.5 §10.11.
func (h *Handler) POSTMirrorUsagePoint(w http.ResponseWriter, req *http.Request) {
	h.appendMeterReadings(w, req)
}

// GETMirrorMeterReadingList returns the reconstructed MirrorMeterReadingList for /mup/{id1}/mr.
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

	rows, err := h.repo.GetMUPReadings(h.ownerID(sfdi), id)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	mmrs := store.ReconstructMirrorMeterReadings(rows)
	if len(mmrs) == 0 && len(mup.MirrorMeterReading) > 0 {
		mmrs = mup.MirrorMeterReading
	}

	list := &sep.MirrorMeterReadingList{
		List: &sep.List{
			Resource:    &sep.Resource{HrefAttr: "/mup/" + id + "/mr"},
			AllAttr:     uint32(len(mmrs)),
			ResultsAttr: uint32(len(mmrs)),
		},
		MirrorMeterReading: mmrs,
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
	var postRate uint32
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
		postRate = mupPayload.PostRate
	default:
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	owner := h.ownerID(sfdi)
	key := h.buildStoreKey(sfdi, id)
	// Create lightweight MUP header once; subsequent reading POSTs do zero kv writes.
	if !h.repo.HasKey(key) {
		m := sep.NormalizeMRID(id)
		rf := sep.RoleFlagsType("00")
		header := &sep.MirrorUsagePoint{
			UsagePointBase: &sep.UsagePointBase{
				IdentifiedObject: &sep.IdentifiedObject{
					Resource: &sep.Resource{HrefAttr: "/mup/" + id},
					MRID:     &sep.MRIDType{HexBinary128: &m},
				},
				RoleFlags:           &rf,
				ServiceCategoryKind: sep.ServiceKind(0),
			},
			DeviceLFDI: lfdi,
			PostRate:   postRate,
		}
		if err := h.repo.SetWithOwner(key, header, owner); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}

	rows := store.ExtractMUPReadingRows(owner, id, incoming)
	if err := h.repo.AppendMUPReadings(req.Context(), rows); err != nil {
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

	owner := h.ownerID(sfdi)
	key := h.buildStoreKey(sfdi, id)
	val, ok := h.repo.Get(key)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rows, err := h.repo.GetMUPReadings(owner, id)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if err := h.repo.DeleteMUPReadings(owner, id); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	h.repo.Delete(key)

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	if mup, ok := val.(*sep.MirrorUsagePoint); ok {
		_ = sep.WriteXML(w, attachReadings(mup, rows))
	}
}
