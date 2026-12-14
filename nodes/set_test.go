package nodes

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/flowdsl/flowdsl-go/pkg/component"
	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
)

// The set carries every handler New builds except the MailNew source, each
// built fresh from the host, with its input fields declared.
func TestSet(t *testing.T) {
	s := Set()
	idx, err := component.NewIndex(s)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for id := range New(Deps{}) {
		if id != "flowdsl/mail-new" && id != "flowdsl/file-new" {
			want = append(want, id)
		}
	}
	sort.Strings(want)
	if got := idx.IDs(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("set %v, handlers %v", got, want)
	}

	// Every node in the set has a manifest next to the handlers.
	for _, id := range idx.IDs() {
		if _, err := node.LoadManifest(filepath.Join(".", strings.TrimPrefix(id, "flowdsl/")+".flowdsl-node.json")); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}

	h := component.NewHost()
	n, _ := idx.Node("flowdsl/mail-draft")
	if _, err := n.New(h); err == nil {
		t.Fatal("built without credentials")
	}
	component.Provide[connect.Credentials](h, &fakeCreds{})
	a, err := n.New(h)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := n.New(h)
	if a == b || a.OperationID() == "" {
		t.Fatal("each placement gets a fresh handler")
	}
	for _, id := range idx.IDs() {
		n, _ := idx.Node(id)
		if len(n.Input) == 0 {
			t.Errorf("%s declares no input fields", id)
		}
		if (n.Effect == component.EffectNone) != (n.DryRunVerb == "") {
			t.Errorf("%s: effect %q with dry-run verb %q", id, n.Effect, n.DryRunVerb)
		}
	}
	if n, _ := idx.Node("flowdsl/mail-label"); n.Check(nil, node.NewPacket(map[string]any{"messageId": "m"})) == nil {
		t.Fatal("label without a label passed its check")
	}
}
