package mail

import (
	"errors"
	"reflect"
	"testing"

	"github.com/flowdsl/integrations/packet"
)

func TestReplyRecipients(t *testing.T) {
	ada := packet.Address{Name: "Ada", Address: "ada@client.example"}
	books := packet.Address{Address: "bookkeeper@office.example"}
	for _, c := range []struct {
		name    string
		from    packet.Address
		replyTo []packet.Address
		want    []packet.Address
		err     error
	}{
		{"the sender", ada, nil, []packet.Address{ada}, nil},
		{"Reply-To over the sender", ada, []packet.Address{books}, []packet.Address{books}, nil},
		{"empty Reply-To entries are skipped", ada, []packet.Address{{}}, []packet.Address{ada}, nil},
		{"no one", packet.Address{}, nil, nil, ErrNoReplyRecipient},
	} {
		got, err := ReplyRecipients(c.from, c.replyTo)
		if !errors.Is(err, c.err) || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, %v; want %v, %v", c.name, got, err, c.want, c.err)
		}
	}
}

func TestReplySubject(t *testing.T) {
	for in, want := range map[string]string{"Termin": "Re: Termin", "RE: Termin": "RE: Termin", "re:x": "re:x", "": "Re: "} {
		if got := ReplySubject(in); got != want {
			t.Errorf("ReplySubject(%q) = %q, want %q", in, got, want)
		}
	}
}
