package billing

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

func TestSumNeverAddsAcrossCurrencies(t *testing.T) {
	got := Sum([]packet.Money{
		{Amount: "12.50", Currency: "EUR"}, {Amount: "0.5", Currency: "EUR"}, {Amount: "3000", Currency: "JPY"},
		{Amount: "1.250", Currency: "KWD"}, {Amount: "7"}, {Amount: "1e3", Currency: "EUR"}, {Amount: "-2.00", Currency: "EUR"},
	})
	want := []packet.Money{{Amount: "11.00", Currency: "EUR"}, {Amount: "3000", Currency: "JPY"}, {Amount: "1.250", Currency: "KWD"}, {Amount: "7"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	if got := Sum(nil); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

func TestOpenUnknownProvider(t *testing.T) {
	var ue *UnsupportedError
	if _, err := Open(context.Background(), connect.Account{Provider: "nobody"}); !errors.As(err, &ue) {
		t.Errorf("%v", err)
	}
}
