package sep

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFormatSFDI_IEEE2030_5_Section6_3_3(t *testing.T) {
	tests := []struct {
		name     string
		lfdi     string
		wantStr  string
		wantUint SFDIType
	}{
		{
			// IEEE 2030.5 §6.3.3 example:
			// 0x090B816C1 = 2427983553 -> "02427983553"
			// sum = 0+2+4+2+7+9+8+3+5+5+3 = 48 -> check digit = (10 - 8) % 10 = 2
			name:     "leading zero 11-digit prefix preserves 12-digit zero padding",
			lfdi:     "090B816C1A000000000000000000000000000000",
			wantStr:  "024279835532",
			wantUint: 24279835532,
		},
		{
			// CSIP / IEEE 2030.5 test vector:
			// 0x3E4F45AB3 = 16726121139 -> sum = 1+6+7+2+6+1+2+1+1+3+9 = 39 -> check = 1
			name:     "11-digit prefix with plain sum check digit (not Luhn)",
			lfdi:     "3E4F45AB31B5D123456789ABCDEF0123456789AB",
			wantStr:  "167261211391",
			wantUint: 167261211391,
		},
		{
			// All zeros: 0x000000000 -> "00000000000" -> sum = 0 -> check = 0 -> "000000000000"
			name:     "all zeros",
			lfdi:     "0000000000000000000000000000000000000000",
			wantStr:  "000000000000",
			wantUint: 0,
		},
		{
			// Max 36-bit value: 0xFFFFFFFFF = 68719476735
			// sum = 6+8+7+1+9+4+7+6+7+3+5 = 63 -> check = (10 - 3) % 10 = 7
			name:     "max 36-bit value",
			lfdi:     "FFFFFFFFF0000000000000000000000000000000",
			wantStr:  "687194767357",
			wantUint: 687194767357,
		},
		{
			// Sum already divisible by 10: 0x000000013 = 19 -> "00000000019" -> sum = 10 -> check = 0
			name:     "sum divisible by 10 yields check digit 0",
			lfdi:     "0000000130000000000000000000000000000000",
			wantStr:  "000000000190",
			wantUint: 190,
		},
		{
			// Lowercase hex and colon-delimited fingerprint
			name:     "colon-delimited lowercase hex",
			lfdi:     "09:0b:81:6c:1a:00",
			wantStr:  "024279835532",
			wantUint: 24279835532,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotStr, err := FormatSFDI(tc.lfdi)
			if err != nil {
				t.Fatalf("FormatSFDI(%q) error: %v", tc.lfdi, err)
			}
			if len(gotStr) != 12 {
				t.Fatalf("FormatSFDI(%q) length = %d, want 12 (%q)", tc.lfdi, len(gotStr), gotStr)
			}
			if gotStr != tc.wantStr {
				t.Errorf("FormatSFDI(%q) = %q, want %q", tc.lfdi, gotStr, tc.wantStr)
			}

			// Verify plain sum of all 12 digits is divisible by 10.
			total := 0
			for i := 0; i < len(gotStr); i++ {
				total += int(gotStr[i] - '0')
			}
			if total%10 != 0 {
				t.Errorf("sum of all 12 SFDI digits (%d) not divisible by 10 for %q", total, gotStr)
			}

			gotUint, err := ToSFDI(tc.lfdi)
			if err != nil {
				t.Fatalf("ToSFDI(%q) error: %v", tc.lfdi, err)
			}
			if gotUint != tc.wantUint {
				t.Errorf("ToSFDI(%q) = %d, want %d", tc.lfdi, gotUint, tc.wantUint)
			}
			if formatted := FormatSFDIValue(gotUint); formatted != tc.wantStr {
				t.Errorf("FormatSFDIValue(%d) = %q, want %q", gotUint, formatted, tc.wantStr)
			}
		})
	}
}

func TestSFDIFromDigestAndCertConsistency(t *testing.T) {
	certBytes := []byte("sample-der-certificate-bytes-for-sfdi-test")
	digest := sha256.Sum256(certBytes)

	fromDigest, err := SFDIFromDigest(digest[:])
	if err != nil {
		t.Fatalf("SFDIFromDigest error: %v", err)
	}
	fromCert := SFDIFromCert(certBytes)
	lfdi := ComputeLFDI(certBytes)
	fromLFDI, err := FormatSFDI(lfdi)
	if err != nil {
		t.Fatalf("FormatSFDI(lfdi) error: %v", err)
	}

	if fromDigest != fromCert || fromCert != fromLFDI {
		t.Fatalf("mismatch: digest=%q cert=%q lfdi=%q", fromDigest, fromCert, fromLFDI)
	}
	if len(fromCert) != 12 {
		t.Fatalf("expected 12-digit SFDI, got %q", fromCert)
	}

	// Verify top 36 bits of 5 bytes matches 9 hex chars of LFDI.
	raw5, _ := hex.DecodeString("090B816C1F")
	got5, err := SFDIFromDigest(raw5)
	if err != nil {
		t.Fatalf("SFDIFromDigest(raw5) error: %v", err)
	}
	if got5 != "024279835532" {
		t.Errorf("SFDIFromDigest(090B816C1F) = %q, want 024279835532", got5)
	}
}

func TestFormatSFDI_Errors(t *testing.T) {
	if _, err := FormatSFDI("12345678"); err == nil {
		t.Error("expected error for short LFDI")
	}
	if _, err := FormatSFDI("ZZZZZZZZZ"); err == nil {
		t.Error("expected error for invalid hex LFDI")
	}
	if _, err := SFDIFromDigest([]byte{1, 2, 3, 4}); err == nil {
		t.Error("expected error for short digest (<5 bytes)")
	}
}

func TestMarshalXML_RootNamespaceAndMRIDAndZeroMultipliers(t *testing.T) {
	mrid := NormalizeMRID("0123456789abcdef0123456789abcdef")
	subj := NormalizeMRID("frq-subject-1")
	now := TimeType(1735128000)

	frp := &FlowReservationResponse{
		Event: &Event{
			RespondableSubscribableIdentifiedObject: &RespondableSubscribableIdentifiedObject{
				RespondableResource: &RespondableResource{
					Resource: &Resource{HrefAttr: "/frp/1"},
				},
				MRID: &MRIDType{HexBinary128: &mrid},
			},
			CreationTime: &now,
			EventStatus: &EventStatus{
				CurrentStatus: 0,
				DateTime:      &now,
			},
			Interval: &DateTimeInterval{Duration: 300, Start: &now},
		},
		EnergyAvailable: &SignedRealEnergy{Multiplier: 0, Value: 417},
		PowerAvailable:  &ActivePower{Multiplier: 0, Value: 5000},
		Subject:         &MRIDType{HexBinary128: &subj},
	}

	raw, err := MarshalXML(frp)
	if err != nil {
		t.Fatalf("MarshalXML error: %v", err)
	}
	xmlStr := string(raw)

	if !strings.HasPrefix(xmlStr, `<FlowReservationResponse xmlns="urn:ieee:std:2030.5:ns"`) {
		t.Fatalf("missing root xmlns on FlowReservationResponse: %s", xmlStr)
	}
	if strings.Contains(xmlStr, `xmlns=""`) {
		t.Fatalf("unexpected child xmlns=\"\" in marshaled XML: %s", xmlStr)
	}
	if strings.Contains(xmlStr, "<HexBinary128>") {
		t.Fatalf("MRIDType must not emit nested <HexBinary128>: %s", xmlStr)
	}
	if !strings.Contains(xmlStr, "<mRID>0123456789ABCDEF0123456789ABCDEF</mRID>") {
		t.Fatalf("expected plain hex <mRID>, got: %s", xmlStr)
	}
	if !strings.Contains(xmlStr, "<subject>"+subj+"</subject>") {
		t.Fatalf("expected plain hex <subject>, got: %s", xmlStr)
	}
	if strings.Count(xmlStr, "<multiplier>0</multiplier>") != 2 {
		t.Fatalf("expected zero <multiplier>0</multiplier> for both energyAvailable and powerAvailable: %s", xmlStr)
	}

	// Verify round-trip Unmarshal restores MRID and Subject cleanly.
	var decoded FlowReservationResponse
	if err := xml.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("xml.Unmarshal error: %v", err)
	}
	if decoded.MRID == nil || decoded.MRID.HexBinary128 == nil || *decoded.MRID.HexBinary128 != mrid {
		t.Fatalf("round-trip MRID mismatch: got %+v, want %q", decoded.MRID, mrid)
	}
	if decoded.Subject == nil || decoded.Subject.HexBinary128 == nil || *decoded.Subject.HexBinary128 != subj {
		t.Fatalf("round-trip Subject mismatch: got %+v, want %q", decoded.Subject, subj)
	}

	// Verify WriteXML sets Content-Type: application/sep+xml and root xmlns.
	rec := httptest.NewRecorder()
	if err := WriteXML(rec, frp); err != nil {
		t.Fatalf("WriteXML error: %v", err)
	}
	if ct := rec.Header().Get("Content-Type"); ct != ContentType {
		t.Fatalf("WriteXML Content-Type = %q, want %q", ct, ContentType)
	}
	if !strings.Contains(rec.Body.String(), `xmlns="urn:ieee:std:2030.5:ns"`) {
		t.Fatalf("WriteXML body missing root xmlns: %s", rec.Body.String())
	}
}

func TestControlSimpleContent(t *testing.T) {
	const payload = `<DERControlBase><opModConnect>false</opModConnect><opModEnergize>false</opModEnergize><opModFixedW disabled="false">-500</opModFixedW><opModMaxLimW>8000</opModMaxLimW></DERControlBase>`
	var b DERControlBase
	if err := DecodeXML(strings.NewReader(payload), &b); err != nil {
		t.Fatal(err)
	}
	data, err := xml.Marshal(b)
	if err != nil || string(data) != payload {
		t.Fatalf("control round trip %s, %v", data, err)
	}
}

func TestStrictXML(t *testing.T) {
	for _, body := range []string{"", "text", "<Other/>", "<DERCurve/><DERCurve/>", "<DERCurve/>trailing", "<DERCurve><mRID>000</mRID></DERCurve>", "<DERCurve><mRID>XX</mRID></DERCurve>", "<DERCurve><mRID>" + strings.Repeat("00", 17) + "</mRID></DERCurve>"} {
		if DecodeXML(strings.NewReader(body), &DERCurve{}) == nil {
			t.Errorf("accepted %q", body)
		}
	}
	for _, dest := range []any{new(HexBinary8), new(HexBinary16), new(HexBinary32), new(HexBinary48), new(HexBinary64), new(HexBinary128), new(HexBinary160)} {
		for _, invalid := range []string{"GG", "ABC"} {
			if xml.Unmarshal([]byte("<x>"+invalid+"</x>"), dest) == nil {
				t.Errorf("%T accepted %s", dest, invalid)
			}
		}
	}
}

func TestRootNamespace(t *testing.T) {
	for _, prefix := range []string{"\ufeff", `<?xml version="1.0"?><!-- <root> -->`, `<!DOCTYPE Time [<!ELEMENT Time ANY>]>`} {
		in := prefix + `<Time name="a > b" xmlns:p="urn:p"><x xmlns="urn:child"/></Time>`
		want := prefix + `<Time xmlns="` + Namespace + `" name="a > b" xmlns:p="urn:p"><x xmlns="urn:child"/></Time>`
		got := string(injectRootNamespace([]byte(in)))
		if got != want || string(injectRootNamespace([]byte(got))) != want {
			t.Errorf("unexpected namespace insertion %q", got)
		}
	}
}
func TestWriteXMLFailure(t *testing.T) {
	w := httptest.NewRecorder()
	if err := WriteXML(w, make(chan int)); err == nil || w.Code != 500 || !strings.Contains(w.Body.String(), "<reasonCode>0</reasonCode>") {
		t.Fatalf("%d %s %v", w.Code, w.Body, err)
	}
}
func TestApplyListQuery(t *testing.T) {
	var items []*BillingPeriod
	for i := int64(0); i < 5; i++ {
		start := i
		items = append(items, &BillingPeriod{Interval: &DateTimeInterval{Start: &start}})
	}
	page, err := ApplyListQuery(httptest.NewRequest("GET", "/?a=1&s=1&l=1", nil), items)
	if err != nil || len(page) != 1 || page[0] != items[3] {
		t.Fatalf("page=%v err=%v", page, err)
	}
	for _, query := range []string{"s=-1", "l=bad", "a=9223372036854775808", "s=1&s=2"} {
		if _, err := ApplyListQuery(httptest.NewRequest("GET", "/?"+query, nil), items); err == nil {
			t.Errorf("accepted %s", query)
		}
	}
}

func TestTimeZoneOffsets(t *testing.T) {
	zone, err := time.LoadLocation("Australia/Lord_Howe")
	if err != nil {
		t.Fatal(err)
	}
	for _, month := range []time.Month{time.January, time.July} {
		instant := time.Date(2025, month, 15, 12, 0, 0, 0, zone)
		got := NewTimeAt(NewResource("/tm"), instant)
		_, offset := instant.Zone()
		if got.CurrentTime != instant.Unix() || got.LocalTime != instant.Unix()+int64(offset) || got.Quality != 7 || got.TzOffset != 37800 || int(got.DstOffset) != offset-37800 {
			t.Fatalf("%v: %+v", instant, got)
		}
	}
}
