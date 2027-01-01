package sep

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const (
	PollRate  = 900
	Namespace = "urn:ieee:std:2030.5:ns"
)

// MarshalXML marshals an IEEE 2030.5 resource and ensures the root element
// declares xmlns="urn:ieee:std:2030.5:ns" without emitting xmlns="" on child
// elements.
func MarshalXML(v any) ([]byte, error) {
	data, err := xml.Marshal(v)
	if err != nil {
		return nil, err
	}
	return injectRootNamespace(data), nil
}

// WriteXML sets the IEEE 2030.5 Content-Type header (application/sep+xml) and
// writes the marshaled XML payload with the root xmlns declaration.
func WriteXML(w http.ResponseWriter, v any) error {
	data, err := MarshalXML(v)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, 0)
		return err
	}
	w.Header().Set("Content-Type", ContentType)
	_, err = w.Write(data)
	return err
}

func injectRootNamespace(data []byte) []byte {
	// Token offsets skip declarations, comments and internal DTD subsets.
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		offset := int(dec.InputOffset())
		tok, err := dec.RawToken()
		if err != nil {
			return data
		}
		root, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		for _, attr := range root.Attr {
			if attr.Name.Space == "" && attr.Name.Local == "xmlns" {
				return data
			}
		}
		nameEnd := offset + 1 + len(root.Name.Local)
		if root.Name.Space != "" {
			nameEnd += len(root.Name.Space) + 1
		}
		nsAttr := []byte(` xmlns="` + Namespace + `"`)
		out := make([]byte, 0, len(data)+len(nsAttr))
		out = append(out, data[:nameEnd]...)
		out = append(out, nsAttr...)
		out = append(out, data[nameEnd:]...)
		return out
	}
}

// NormalizeMRID ensures an mRID string is a valid IEEE 2030.5 HexBinary128
// (even-length uppercase hex string, 2..32 hex chars). If raw is already valid
// even-length hex within 32 chars, it is returned uppercased; otherwise a
// deterministic 32-char uppercase hex digest (SHA-256 truncated to 128 bits)
// is derived from raw.
func NormalizeMRID(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && len(s) <= 32 && len(s)%2 == 0 {
		valid := true
		for i := 0; i < len(s); i++ {
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				valid = false
				break
			}
		}
		if valid {
			return strings.ToUpper(s)
		}
	}
	sum := sha256.Sum256([]byte(s))
	return strings.ToUpper(hex.EncodeToString(sum[:16]))
}

// MarshalText serializes MRIDType as plain hexBinary text rather than a nested
// <HexBinary128> child element.
func (m MRIDType) MarshalText() ([]byte, error) {
	if m.HexBinary128 == nil {
		return nil, nil
	}
	return []byte(*m.HexBinary128), nil
}

// UnmarshalText parses plain hexBinary text into MRIDType.
func (m *MRIDType) UnmarshalText(text []byte) error {
	s := strings.TrimSpace(string(text))
	if err := validateHex(s, 16); err != nil {
		return err
	}
	s = strings.ToUpper(s)
	m.HexBinary128 = &s
	return nil
}

func GetTime() TimeType {
	return TimeType(time.Now().Unix())
}

// ComputeLFDI returns the canonical 160-bit (40 uppercase hex char) IEEE 2030.5
// Long Form Device Identifier (LFDI) derived from a certificate's DER-encoded bytes.
func ComputeLFDI(certRaw []byte) string {
	hash := sha256.Sum256(certRaw)
	return strings.ToUpper(hex.EncodeToString(hash[:20]))
}

// SFDIFromDigest computes the canonical 12-digit IEEE 2030.5 §6.3.3 SFDI string
// from the first 5 bytes (top 36 bits) of a SHA-256 digest or LFDI byte slice.
func SFDIFromDigest(digest []byte) (string, error) {
	if len(digest) < 5 {
		return "", fmt.Errorf("digest too short for SFDI: need at least 5 bytes, got %d", len(digest))
	}
	// Left-truncate to the top 36 bits from the first 5 bytes.
	val := (uint64(digest[0]) << 28) |
		(uint64(digest[1]) << 20) |
		(uint64(digest[2]) << 12) |
		(uint64(digest[3]) << 4) |
		(uint64(digest[4]) >> 4)
	return formatSFDI36(val), nil
}

// SFDIFromCert computes the canonical 12-digit IEEE 2030.5 §6.3.3 SFDI string
// directly from DER-encoded certificate bytes.
func SFDIFromCert(certRaw []byte) string {
	hash := sha256.Sum256(certRaw)
	sfdi, _ := SFDIFromDigest(hash[:])
	return sfdi
}

// FormatSFDI computes the canonical 12-digit IEEE 2030.5 §6.3.3 SFDI string
// from a hex-encoded LFDI or SHA-256 fingerprint (at least 9 hex chars / 36 bits).
//
// Per IEEE 2030.5 §6.3.3:
//  1. Left-truncate to the top 36 bits (first 9 hex characters / top 36 bits of first 5 bytes).
//  2. Represent as an 11-digit zero-padded decimal string.
//  3. Compute the check digit as (10 - (sum_of_digits % 10)) % 10 (plain sum, NOT Luhn).
//  4. Append the check digit to produce a 12-digit SFDI string.
func FormatSFDI(lfdi string) (string, error) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(lfdi), ":", "")
	cleaned = strings.ReplaceAll(cleaned, "-", "")
	if len(cleaned) < 9 {
		return "", fmt.Errorf("lfdi too short: %s", lfdi)
	}
	val, err := strconv.ParseUint(cleaned[:9], 16, 64)
	if err != nil {
		return "", fmt.Errorf("invalid hex in lfdi %q: %w", lfdi, err)
	}
	return formatSFDI36(val), nil
}

// FormatSFDIValue formats an SFDIType numeric value as a canonical 12-digit zero-padded string.
func FormatSFDIValue(sfdi SFDIType) string {
	return fmt.Sprintf("%012d", sfdi)
}

func formatSFDI36(val uint64) string {
	// Mask to 36 bits and zero-pad to 11 decimal digits (max 2^36 - 1 = 68719476735).
	decStr := fmt.Sprintf("%011d", val&((1<<36)-1))
	sum := 0
	for i := 0; i < len(decStr); i++ {
		sum += int(decStr[i] - '0')
	}
	checkDigit := (10 - (sum % 10)) % 10
	return fmt.Sprintf("%s%d", decStr, checkDigit)
}

// ToSFDI converts a hex-encoded LFDI string into a numeric SFDIType using
// the canonical IEEE 2030.5 §6.3.3 derivation.
func ToSFDI(lfdi string) (SFDIType, error) {
	sfdiStr, err := FormatSFDI(lfdi)
	if err != nil {
		return 0, err
	}
	sfdi, err := strconv.ParseUint(sfdiStr, 10, 64)
	if err != nil {
		return 0, err
	}
	return sfdi, nil
}

func NewLink(href string) *Link {
	return &Link{
		HrefAttr: href,
	}
}

func NewListLink(link *Link, all UInt32) *ListLink {
	return &ListLink{
		AllAttr: all,
		Link:    link,
	}
}

func NewResource(href string) *Resource {
	return &Resource{
		HrefAttr: href,
	}
}

func NewList(resource *Resource, all UInt32, result UInt32) *List {
	return &List{
		Resource:    resource,
		AllAttr:     all,
		ResultsAttr: result,
	}
}

func NewFunctionSetAssignmentsBase(resource *Resource) *FunctionSetAssignmentsBase {
	return &FunctionSetAssignmentsBase{
		Resource: resource,
	}
}

func NewDeviceCapability(fsab *FunctionSetAssignmentsBase) *DeviceCapability {
	return &DeviceCapability{
		PollRateAttr:               PollRate,
		FunctionSetAssignmentsBase: fsab,
	}
}

func NewAbstractDevice(resource *Resource, sfdi SFDIType) *AbstractDevice {
	return &AbstractDevice{
		SubscribableResource: &SubscribableResource{
			Resource: resource,
		},
		SFDI: &sfdi,
	}
}

func NewExternalDevice(adev *AbstractDevice) *ExternalDevice {
	t := time.Now().Unix()
	return &ExternalDevice{
		ChangedTime:    &t,
		Enabled:        Bool(true),
		AbstractDevice: adev,
	}
}

func NewEndDevice(ext *ExternalDevice) *EndDevice {
	return &EndDevice{
		ExternalDevice: ext,
	}
}

func NewEndDeviceList() *EndDeviceList {
	return &EndDeviceList{
		PollRateAttr:     PollRate,
		EndDevice:        make([]*EndDevice, 0),
		SubscribableList: &SubscribableList{},
	}
}

func NewRegistration(resource *Resource, dt *TimeType, pin *PINType) *Registration {
	return &Registration{
		Resource:           resource,
		DateTimeRegistered: dt,
		PIN:                pin,
		PollRateAttr:       PollRate,
	}
}

func NewTime(resource *Resource) *Time {
	return NewTimeAt(resource, time.Now())
}

// NewTimeAt represents the same instant as UTC, local time and zone offsets.
// The DST adjustment is separate from the standard UTC offset.
func NewTimeAt(resource *Resource, t time.Time) *Time {
	_, offset := t.Zone()
	standard := offset
	var start, end int64
	if t.IsDST() {
		a, b := t.ZoneBounds()
		if !a.IsZero() && !b.IsZero() {
			_, standard = a.Add(-time.Second).Zone()
			start, end = a.Unix(), b.Unix()
		}
	}
	return &Time{
		PollRateAttr: PollRate,
		Resource:     resource,
		CurrentTime:  t.Unix(),
		LocalTime:    t.Unix() + int64(offset),
		TzOffset:     TimeOffsetType(standard),
		DstOffset:    TimeOffsetType(offset - standard),
		DstStartTime: start,
		DstEndTime:   end,
		Quality:      7,
	}
}

func NewFlowReservationRequestList(list *List) *FlowReservationRequestList {
	return &FlowReservationRequestList{
		List:                   list,
		PollRateAttr:           PollRate,
		FlowReservationRequest: make([]*FlowReservationRequest, 0),
	}
}

// WriteError returns an IEEE 2030.5 Error resource with the supplied HTTP status.
func WriteError(w http.ResponseWriter, status int, reasonCode uint16) {
	data, err := MarshalXML(&Error{ReasonCode: reasonCode})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", ContentType)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func validateHex(value string, maxBytes int) error {
	if len(value) == 0 || len(value) > 2*maxBytes {
		return fmt.Errorf("invalid hexBinary size")
	}
	_, err := hex.DecodeString(value)
	return err
}

// DecodeXML accepts exactly one SEP resource of the expected type.
func DecodeXML(r io.Reader, v any) error {
	dec := xml.NewDecoder(r)
	seen := false
	for {
		tok, err := dec.Token()
		if err == io.EOF && seen {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if seen || t.Name.Local != reflect.TypeOf(v).Elem().Name() || (t.Name.Space != "" && t.Name.Space != Namespace) {
				return fmt.Errorf("unexpected XML root %s", t.Name.Local)
			}
			if err := dec.DecodeElement(v, &t); err != nil {
				return err
			}
			seen = true
		case xml.CharData:
			if !seen {
				t = bytes.TrimPrefix(t, []byte("\ufeff"))
			}
			if len(bytes.TrimSpace(t)) != 0 {
				return fmt.Errorf("unexpected text")
			}
		case xml.Directive:
			return fmt.Errorf("unexpected directive")
		}
	}
}

// NewID returns a UUIDv4 encoded as a 128-bit SEP identifier.
func NewID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// NewMRID builds a normalized identifier for generated resources.
func NewMRID(raw string) *MRIDType {
	m := NormalizeMRID(raw)
	return &MRIDType{HexBinary128: &m}
}

// Bool is a convenience for explicitly setting an optional XML boolean.
func Bool(value bool) *bool { return &value }

func decodeHex[T ~string](v *T, data []byte, size int) error {
	s := strings.TrimSpace(string(data))
	if s != "" {
		if err := validateHex(s, size); err != nil {
			return err
		}
	}
	*v = T(s)
	return nil
}

func (v *HexBinary8) UnmarshalText(data []byte) error   { return decodeHex(v, data, 1) }
func (v *HexBinary16) UnmarshalText(data []byte) error  { return decodeHex(v, data, 2) }
func (v *HexBinary32) UnmarshalText(data []byte) error  { return decodeHex(v, data, 4) }
func (v *HexBinary48) UnmarshalText(data []byte) error  { return decodeHex(v, data, 6) }
func (v *HexBinary64) UnmarshalText(data []byte) error  { return decodeHex(v, data, 8) }
func (v *HexBinary128) UnmarshalText(data []byte) error { return decodeHex(v, data, 16) }
func (v *HexBinary160) UnmarshalText(data []byte) error { return decodeHex(v, data, 20) }

// EnsureEventID initializes the optional embedded event chain before accessing
// promoted fields. A supplied mRID remains stable on retries.
func EnsureEventID(event **RandomizableEvent) string {
	if *event == nil {
		*event = &RandomizableEvent{}
	}
	e := *event
	if e.Event == nil {
		e.Event = &Event{}
	}
	if e.RespondableSubscribableIdentifiedObject == nil {
		e.RespondableSubscribableIdentifiedObject = &RespondableSubscribableIdentifiedObject{}
	}
	if e.MRID == nil || e.MRID.HexBinary128 == nil {
		e.MRID = NewMRID(NewID())
	} else {
		e.MRID = NewMRID(*e.MRID.HexBinary128)
	}
	if e.CreationTime == nil {
		t := GetTime()
		e.CreationTime = &t
	}
	if e.EventStatus == nil {
		e.EventStatus = &EventStatus{}
	}
	if e.EventStatus.DateTime == nil {
		e.EventStatus.DateTime = e.CreationTime
	}
	if e.Interval == nil {
		e.Interval = &DateTimeInterval{}
	}
	if e.Interval.Start == nil {
		e.Interval.Start = e.CreationTime
	}
	return *e.MRID.HexBinary128
}

// ApplyListQuery filters timed resources after the supplied epoch before
// applying the zero-based start and limit. Untimed lists support offsets only.
func ApplyListQuery[T any](r *http.Request, items []T) ([]T, error) {
	q := r.URL.Query()
	params := map[string]uint64{"s": 0, "l": uint64(len(items)), "a": 0}
	for name := range params {
		if !q.Has(name) {
			continue
		}
		bits := 32
		if name == "a" {
			bits = 63
		}
		n, err := strconv.ParseUint(q.Get(name), 10, bits)
		if err != nil || len(q[name]) != 1 {
			return nil, fmt.Errorf("invalid list parameter %s", name)
		}
		params[name] = n
	}
	if q.Has("a") {
		filtered := make([]T, 0, len(items))
		for _, item := range items {
			t := listTime(item)
			if t == nil || *t > int64(params["a"]) {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	start := min(params["s"], uint64(len(items)))
	end := min(start+params["l"], uint64(len(items)))
	return items[start:end], nil
}

func listTime(v any) *TimeType {
	var interval *DateTimeInterval
	switch x := v.(type) {
	case *DERControl:
		if x != nil && x.RandomizableEvent != nil && x.Event != nil {
			interval = x.Interval
		}
	case *EndDeviceControl:
		if x != nil && x.RandomizableEvent != nil && x.Event != nil {
			interval = x.Interval
		}
	case *FlowReservationResponse:
		if x != nil && x.Event != nil {
			interval = x.Interval
		}
	case *FlowReservationRequest:
		if x != nil {
			interval = x.IntervalRequested
		}
	case *BillingPeriod:
		if x != nil {
			interval = x.Interval
		}
	case *DERCurve:
		if x != nil {
			return x.CreationTime
		}
	case *EndDevice:
		if x != nil && x.ExternalDevice != nil {
			return x.ChangedTime
		}
	case *Notification:
		if x != nil {
			return x.CreatedDateTime
		}
	case *CreditRegister:
		if x != nil {
			return x.EffectiveTime
		}
	case *MirrorMeterReading:
		if x != nil {
			if x.LastUpdateTime != nil {
				return x.LastUpdateTime
			}
			if x.Reading != nil && x.Reading.ReadingBase != nil {
				interval = x.Reading.TimePeriod
			}
			if len(x.MirrorReadingSet) > 0 && x.MirrorReadingSet[0] != nil && x.MirrorReadingSet[0].ReadingSetBase != nil {
				interval = x.MirrorReadingSet[0].TimePeriod
			}
		}
	case *Response:
		if x != nil {
			return x.CreatedDateTime
		}
	}
	if interval == nil {
		return nil
	}
	return interval.Start
}

func (l *List) setCounts(all, results uint32)             { l.AllAttr, l.ResultsAttr = all, results }
func (l *SubscribableList) setCounts(all, results uint32) { l.AllAttr, l.ResultsAttr = all, results }

// WriteList reports the unpaginated count in all and the page size in results.
func WriteList[T any](w http.ResponseWriter, r *http.Request, list interface{ setCounts(uint32, uint32) }, items *[]T) {
	page, err := ApplyListQuery(r, *items)
	if err != nil {
		WriteError(w, http.StatusBadRequest, 1)
		return
	}
	list.setCounts(uint32(len(*items)), uint32(len(page)))
	*items = page
	_ = WriteXML(w, list)
}
