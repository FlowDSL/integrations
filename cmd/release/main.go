// Command release keeps the node manifests' scopes, versions and releases
// honest.
//
//	go run ./cmd/release scopes [-check]      write scopes.json from oauth's scope tables
//	go run ./cmd/release compat -base REF     every changed manifest bumps its version enough
//	go run ./cmd/release bump -prev TAG -next TAG
//	                                          the repo version bump covers every manifest change
//	go run ./cmd/release index -tag TAG       print the release index (ids, versions, digests, scopes)
//
// Versions and classes follow the FlowDSL spec, "Revisions and
// Compatibility" (flowdsl-go pkg/compat). A new scope, a removed port or a
// new required setting is breaking, so it needs a major bump (a minor bump
// while the manifest is 0.y.z).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/flowdsl/flowdsl-go/pkg/compat"
	"github.com/flowdsl/flowdsl-go/pkg/revision"
	"github.com/flowdsl/flowdsl-go/pkg/semver"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/oauth"
)

const (
	scopesFile  = "scopes.json"
	manifestDir = "nodes"
	module      = "github.com/flowdsl/integrations"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "scopes":
		err = cmdScopes(os.Args[2:])
	case "compat":
		err = cmdCompat(os.Args[2:])
	case "bump":
		err = cmdBump(os.Args[2:])
	case "index":
		err = cmdIndex(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: release scopes [-check] | compat -base REF | bump -prev TAG -next TAG | index -tag TAG")
	os.Exit(2)
}

// ---- scopes ----

// ScopesDoc is scopes.json: the OAuth scope tables as data, so tools that
// don't run Go (the manifest build, a catalog, a consent screen) read the
// same values the host asks for.
type ScopesDoc struct {
	Comment   string                   `json:"$comment"`
	Providers map[string]ProviderTable `json:"providers"`
}

// ProviderTable is one provider's scope table.
type ProviderTable struct {
	// Kinds are the profile kinds signed in with this provider, offered or
	// pending (connect.Providers): a node of one of these kinds needs an
	// entry in Nodes.
	Kinds   []string            `json:"kinds"`
	Base    []string            `json:"base"`
	Nodes   map[string][]string `json:"nodes"`
	Implies map[string][]string `json:"implies"`
	// NotOffered: scopes built but not asked for until a host turns the
	// capability on (oauth.ScopeTable.NotOffered). Keep them off consent
	// screens and verification lists until then.
	NotOffered map[string]string `json:"notOffered,omitempty"`
}

func scopesDoc() ScopesDoc {
	doc := ScopesDoc{
		Comment:   "Generated from oauth/providers.go by `go run ./cmd/release scopes`. Do not edit.",
		Providers: map[string]ProviderTable{},
	}
	for _, p := range []string{connect.Microsoft365, connect.Google, connect.Xero} {
		t, ok := oauth.Scopes(p)
		if !ok {
			continue
		}
		doc.Providers[p] = ProviderTable{Kinds: oauthKinds(p), Base: orEmpty(t.Base), Nodes: t.Nodes, Implies: t.Implies, NotOffered: t.NotOffered}
	}
	return doc
}

// oauthKinds lists the profile kinds provider signs in for, offered or
// pending, sorted.
func oauthKinds(provider string) []string {
	info := connect.Providers[provider]
	out := []string{}
	for _, k := range []string{connect.KindMail, connect.KindCalendar, connect.KindSpreadsheet, connect.KindAccounting, connect.KindShop, connect.KindChat} {
		if connect.OAuthKind(k) && info.SignsInFor(k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func cmdScopes(args []string) error {
	fs := flag.NewFlagSet("scopes", flag.ExitOnError)
	check := fs.Bool("check", false, "fail if scopes.json is stale")
	fs.Parse(args)
	b, err := json.MarshalIndent(scopesDoc(), "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if *check {
		cur, _ := os.ReadFile(scopesFile)
		if !bytes.Equal(cur, b) {
			return errors.New("scopes.json is stale: run `go run ./cmd/release scopes`, then `npm run build`")
		}
		return nil
	}
	if err := os.WriteFile(scopesFile, b, 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", scopesFile)
	return nil
}

// ---- manifests ----

type manifestSet map[string]map[string]any // id -> manifest

func parseManifest(name string, b []byte) (map[string]any, error) {
	v, err := revision.ParseJSON(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: not an object", name)
	}
	return m, nil
}

func workingManifests() (manifestSet, error) {
	files, err := filepath.Glob(filepath.Join(manifestDir, "*.flowdsl-node.json"))
	if err != nil {
		return nil, err
	}
	out := manifestSet{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		m, err := parseManifest(f, b)
		if err != nil {
			return nil, err
		}
		out[str(m, "id")] = m
	}
	return out, nil
}

// manifestsAt reads the manifests as they were at a git ref.
func manifestsAt(ref string) (manifestSet, error) {
	list, err := git("ls-tree", "--name-only", ref, manifestDir+"/")
	if err != nil {
		return nil, err
	}
	out := manifestSet{}
	for _, f := range strings.Fields(list) {
		if !strings.HasSuffix(f, ".flowdsl-node.json") {
			continue
		}
		b, err := git("show", ref+":"+f)
		if err != nil {
			return nil, err
		}
		m, err := parseManifest(ref+":"+f, []byte(b))
		if err != nil {
			return nil, err
		}
		out[str(m, "id")] = m
	}
	return out, nil
}

func git(args ...string) (string, error) {
	var out, errb bytes.Buffer
	cmd := exec.Command("git", args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// manifestChange is one manifest's change between two sets.
type manifestChange struct {
	ID         string
	OldVersion string
	NewVersion string
	Class      compat.Class
	Report     *compat.Report
	Problem    string
}

// compareSets classifies every manifest change from old to new and checks
// each manifest's own version bump.
func compareSets(old, new manifestSet) ([]manifestChange, error) {
	ids := map[string]bool{}
	for id := range old {
		ids[id] = true
	}
	for id := range new {
		ids[id] = true
	}
	var sorted []string
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)

	var out []manifestChange
	for _, id := range sorted {
		o, oh := old[id]
		n, nh := new[id]
		switch {
		case !nh:
			out = append(out, manifestChange{ID: id, OldVersion: str(o, "version"), Class: compat.Breaking,
				Problem: "manifest removed: flows that lock it can no longer be installed; deprecate it instead"})
			continue
		case !oh:
			out = append(out, manifestChange{ID: id, NewVersion: str(n, "version"), Class: compat.Minor})
			continue
		}
		r, err := compat.CompareManifests(o, n)
		if err != nil {
			return nil, err
		}
		c := manifestChange{ID: id, OldVersion: str(o, "version"), NewVersion: str(n, "version"), Class: r.Class, Report: r}
		switch {
		case r.Class == compat.None && c.OldVersion == c.NewVersion:
			continue
		case r.Class == compat.None:
			// Only the version (or publish state) moved: allowed.
		case c.OldVersion == c.NewVersion:
			c.Problem = fmt.Sprintf("%s change without a version bump (%s)", r.Class, c.OldVersion)
		default:
			if err := compat.CheckBump(c.OldVersion, c.NewVersion, r.Class); err != nil {
				c.Problem = err.Error()
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func printChanges(changes []manifestChange) (problems int) {
	if len(changes) == 0 {
		fmt.Println("No manifest changes.")
		return 0
	}
	for _, c := range changes {
		mark := "✓"
		if c.Problem != "" {
			mark = "✗"
			problems++
		}
		fmt.Printf("%s %s %s -> %s: %s\n", mark, c.ID, orDash(c.OldVersion), orDash(c.NewVersion), c.Class)
		if c.Report != nil {
			for _, ch := range c.Report.Changes {
				fmt.Printf("    %-8s %-22s %s %s\n", ch.Class, ch.Kind, ch.Path, ch.Detail)
			}
			for _, s := range c.Report.Consent.NewScopes {
				fmt.Printf("    consent: %s scope %s\n", s.Provider, s.Scope)
			}
		}
		if c.Problem != "" {
			fmt.Printf("    problem: %s\n", c.Problem)
		}
	}
	return problems
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func cmdCompat(args []string) error {
	fs := flag.NewFlagSet("compat", flag.ExitOnError)
	base := fs.String("base", "", "git ref to compare against (e.g. origin/main)")
	fs.Parse(args)
	if *base == "" {
		usage()
	}
	old, err := manifestsAt(*base)
	if err != nil {
		return err
	}
	cur, err := workingManifests()
	if err != nil {
		return err
	}
	changes, err := compareSets(old, cur)
	if err != nil {
		return err
	}
	if n := printChanges(changes); n > 0 {
		return fmt.Errorf("%d manifest(s) need a larger version bump", n)
	}
	return nil
}

// ---- release ----

func cmdBump(args []string) error {
	fs := flag.NewFlagSet("bump", flag.ExitOnError)
	prev := fs.String("prev", "", "previous release tag (empty for the first release)")
	next := fs.String("next", "", "the tag being released, vMAJOR.MINOR.PATCH")
	fs.Parse(args)
	nv, ok := strings.CutPrefix(*next, "v")
	if !ok || !semver.Valid(nv) {
		return fmt.Errorf("tag %q must be v followed by a semantic version", *next)
	}
	if *prev == "" {
		fmt.Printf("%s is the first release.\n", *next)
		return nil
	}
	pv, ok := strings.CutPrefix(*prev, "v")
	if !ok || !semver.Valid(pv) {
		return fmt.Errorf("previous tag %q must be v followed by a semantic version", *prev)
	}
	old, err := manifestsAt(*prev)
	if err != nil {
		return err
	}
	cur, err := workingManifests()
	if err != nil {
		return err
	}
	changes, err := compareSets(old, cur)
	if err != nil {
		return err
	}
	problems := printChanges(changes)
	max := compat.None
	for _, c := range changes {
		if c.Class > max {
			max = c.Class
		}
	}
	if problems > 0 {
		return fmt.Errorf("%d manifest(s) need a larger version bump", problems)
	}
	if max == compat.None {
		max = compat.Patch // a release with no manifest change still moves the Go code
	}
	if err := compat.CheckBump(pv, nv, max); err != nil {
		return fmt.Errorf("release %s -> %s: %w", *prev, *next, err)
	}
	fmt.Printf("%s -> %s covers the largest manifest change (%s).\n", *prev, *next, max)
	return nil
}

// Index is the release asset the workflow repository reads to resolve a
// node range to an exact manifest and lock it.
type Index struct {
	Source string       `json:"source"`
	Nodes  []IndexEntry `json:"nodes"`
}

// IndexEntry is one manifest in a release.
type IndexEntry struct {
	ID                string              `json:"id"`
	Version           string              `json:"version"`
	ManifestDigest    revision.Digest     `json:"manifestDigest"`
	MinRuntimeVersion string              `json:"minRuntimeVersion,omitempty"`
	Published         bool                `json:"published"`
	Scopes            map[string][]string `json:"scopes,omitempty"`
	File              string              `json:"file"`
}

func buildIndex(tag string) (*Index, error) {
	files, err := filepath.Glob(filepath.Join(manifestDir, "*.flowdsl-node.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	idx := &Index{Source: module + "@" + tag, Nodes: []IndexEntry{}}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		m, err := parseManifest(f, b)
		if err != nil {
			return nil, err
		}
		d, err := revision.SumValue(m)
		if err != nil {
			return nil, err
		}
		e := IndexEntry{ID: str(m, "id"), Version: str(m, "version"), ManifestDigest: d,
			MinRuntimeVersion: str(m, "minRuntimeVersion"), File: filepath.ToSlash(f)}
		e.Published, _ = m["published"].(bool)
		if sc, ok := m[compat.ScopesKey].(map[string]any); ok {
			e.Scopes = map[string][]string{}
			for prov, list := range sc {
				for _, s := range list.([]any) {
					e.Scopes[prov] = append(e.Scopes[prov], s.(string))
				}
			}
		}
		idx.Nodes = append(idx.Nodes, e)
	}
	return idx, nil
}

func cmdIndex(args []string) error {
	fs := flag.NewFlagSet("index", flag.ExitOnError)
	tag := fs.String("tag", "", "the release tag")
	fs.Parse(args)
	if *tag == "" {
		usage()
	}
	idx, err := buildIndex(*tag)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(idx)
}
