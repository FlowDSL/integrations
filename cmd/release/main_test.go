package main

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/flowdsl/flowdsl-go/pkg/compat"
	"github.com/flowdsl/integrations/connect"
)

func chdirRoot(t *testing.T) {
	t.Helper()
	wd, _ := os.Getwd()
	if err := os.Chdir("../.."); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
}

// Every manifest on an OAuth account has scopes on every OAuth provider that
// signs in for its kind (Google only for a spreadsheet-account), and every
// scope table entry names such a manifest.
func TestScopeTablesCoverEveryManifest(t *testing.T) {
	chdirRoot(t)
	ms, err := workingManifests()
	if err != nil {
		t.Fatal(err)
	}
	for prov, table := range scopesDoc().Providers {
		for id := range ms {
			if kind := connect.NodeNeeds[id].Kind; !connect.OAuthKind(kind) || !connect.Providers[prov].SignsInFor(kind) {
				if len(table.Nodes[id]) > 0 && !onlyOn(id, prov) {
					t.Errorf("%s: scopes for %s, whose %s account takes none there", prov, id, kind)
				}
				continue
			}
			if len(table.Nodes[id]) == 0 {
				t.Errorf("%s: no scopes for %s", prov, id)
			}
		}
		for id := range table.Nodes {
			if _, ok := ms[id]; !ok {
				t.Errorf("%s: scopes for %s, which has no manifest", prov, id)
			}
		}
	}
}

// The x-scopes written into each manifest equal the scope tables.
func TestManifestScopesMatchTables(t *testing.T) {
	chdirRoot(t)
	ms, err := workingManifests()
	if err != nil {
		t.Fatal(err)
	}
	doc := scopesDoc()
	for id, m := range ms {
		got := map[string][]string{}
		b, _ := json.Marshal(m["x-scopes"])
		json.Unmarshal(b, &got)
		want := map[string][]string{}
		kind := connect.NodeNeeds[id].Kind
		for prov, table := range doc.Providers {
			if (connect.OAuthKind(kind) && connect.Providers[prov].SignsInFor(kind)) || (onlyOn(id, prov) && len(table.Nodes[id]) > 0) {
				want[prov] = table.Nodes[id]
			}
		}
		if !reflect.DeepEqual(got, want) && (len(got) > 0 || len(want) > 0) {
			t.Errorf("%s: x-scopes %v, want %v (run go run ./cmd/release scopes && npm run build)", id, got, want)
		}
	}
}

// onlyOn reports a node that only prov implements (connect.NodeProviders),
// such as teams-send on microsoft-365: its scopes are on that table alone.
func onlyOn(id, prov string) bool {
	ps, ok := connect.NodeProviders[id]
	return ok && len(ps) == 1 && ps[0] == prov
}

func TestScopesFileIsFresh(t *testing.T) {
	chdirRoot(t)
	if err := cmdScopes([]string{"-check"}); err != nil {
		t.Fatal(err)
	}
}

func manifest(version string, mutate func(m map[string]any)) map[string]any {
	m := map[string]any{
		"id": "flowdsl/mail-label", "version": version, "name": "Mail: label",
		"inputs": []any{map[string]any{"name": "MailChangeRequested", "schema": map[string]any{"type": "object"}}},
		"settingsSchema": map[string]any{"type": "object", "required": []any{"account"},
			"properties": map[string]any{"account": map[string]any{"type": "string"}}},
		"x-scopes": map[string]any{"microsoft-365": []any{"Mail.ReadWrite"}},
	}
	if mutate != nil {
		mutate(m)
	}
	return m
}

func TestCompareSets(t *testing.T) {
	newScope := func(m map[string]any) {
		m["x-scopes"] = map[string]any{"microsoft-365": []any{"Mail.ReadWrite", "Mail.Send"}}
	}
	cases := []struct {
		name    string
		old     map[string]any
		new     map[string]any
		class   compat.Class
		problem string
	}{
		{"unchanged", manifest("0.2.0", nil), manifest("0.2.0", nil), compat.None, "skip"},
		{"copy with patch bump", manifest("0.2.0", nil), manifest("0.2.1", func(m map[string]any) { m["name"] = "Label" }), compat.Patch, ""},
		{"copy without bump", manifest("0.2.0", nil), manifest("0.2.0", func(m map[string]any) { m["name"] = "Label" }), compat.Patch, "without a version bump"},
		{"new scope with patch bump", manifest("0.2.0", nil), manifest("0.2.1", newScope), compat.Breaking, "needs a major bump"},
		{"new scope with 0.y bump", manifest("0.2.0", nil), manifest("0.3.0", newScope), compat.Breaking, ""},
		{"version only", manifest("0.2.0", nil), manifest("0.2.1", nil), compat.None, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			changes, err := compareSets(manifestSet{"flowdsl/mail-label": c.old}, manifestSet{"flowdsl/mail-label": c.new})
			if err != nil {
				t.Fatal(err)
			}
			if c.problem == "skip" {
				if len(changes) != 0 {
					t.Fatalf("want no change, got %+v", changes)
				}
				return
			}
			if len(changes) != 1 {
				t.Fatalf("got %+v", changes)
			}
			ch := changes[0]
			if ch.Class != c.class {
				t.Errorf("class %s, want %s", ch.Class, c.class)
			}
			if c.problem == "" && ch.Problem != "" {
				t.Errorf("unexpected problem %q", ch.Problem)
			}
			if c.problem != "" && !strings.Contains(ch.Problem, c.problem) {
				t.Errorf("problem %q, want it to mention %q", ch.Problem, c.problem)
			}
		})
	}

	removed, _ := compareSets(manifestSet{"flowdsl/mail-label": manifest("0.2.0", nil)}, manifestSet{})
	if len(removed) != 1 || removed[0].Problem == "" {
		t.Fatalf("a removed manifest must be a problem: %+v", removed)
	}
	added, _ := compareSets(manifestSet{}, manifestSet{"flowdsl/mail-label": manifest("0.1.0", nil)})
	if len(added) != 1 || added[0].Problem != "" || added[0].Class != compat.Minor {
		t.Fatalf("an added manifest is minor: %+v", added)
	}
}

func TestIndex(t *testing.T) {
	chdirRoot(t)
	idx, err := buildIndex("v0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if idx.Source != "github.com/flowdsl/integrations@v0.1.0" || len(idx.Nodes) != 58 {
		t.Fatalf("index %+v", idx)
	}
	for _, n := range idx.Nodes {
		scoped := connect.OAuthKind(connect.NodeNeeds[n.ID].Kind) || n.ID == "flowdsl/teams-send"
		if !strings.HasPrefix(string(n.ManifestDigest), "sha256:") || n.Version == "" || (len(n.Scopes) == 0) == scoped {
			t.Errorf("entry %+v", n)
		}
	}
}
