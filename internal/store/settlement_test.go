package store

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Tylores/egot/sep"
)

func TestOperationalEncodingCompatibility(t *testing.T) {
	gob.Register(&sep.AccountBalance{})
	want := &sep.AccountBalance{AvailableCredit: &sep.AccountingUnit{Value: 250, Multiplier: -3}, CreditStatus: new(sep.CreditStatusType)}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var old any = sepRecord{Prototype: &sep.AccountBalance{}, Data: data}
	var legacy bytes.Buffer
	if err := gob.NewEncoder(&legacy).Encode(&old); err != nil {
		t.Fatal(err)
	}
	compact, err := encodeValue(want)
	if err != nil {
		t.Fatal(err)
	}
	if len(compact) >= legacy.Len() {
		t.Fatal("account type dictionary not elided")
	}
	for _, raw := range [][]byte{legacy.Bytes(), compact} {
		var got any
		if err := decodeValue(raw, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("decoded %v, error %v", got, err)
		}
	}
}
