package sep

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	PollRate = 900
)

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
		Enabled:        true,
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
	t := time.Now()
	_, tz_offset := t.Zone()
	start, end := t.ZoneBounds()
	offset := 60 * 60

	// need to flip values and offset end by a year if not DST
	if !t.IsDST() {
		offset = 0
		start, end = end, start
		end = end.AddDate(1, 0, 0)
	}

	return &Time{
		PollRateAttr: PollRate,
		Resource:     resource,
		CurrentTime:  t.UTC().Unix(),
		DstStartTime: start.Unix(),
		DstEndTime:   end.Unix(),
		DstOffset:    offset,
		LocalTime:    t.Unix(),
		TzOffset:     tz_offset,
		Quality:      3,
	}
}

func NewFlowReservationRequestList(list *List) *FlowReservationRequestList {
	return &FlowReservationRequestList{
		List:                   list,
		PollRateAttr:           PollRate,
		FlowReservationRequest: make([]*FlowReservationRequest, 0),
	}
}
