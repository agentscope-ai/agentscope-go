package genome

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// FragmentOp is the kind of change Diff reports for a fragment key.
type FragmentOp string

const (
	OpAdd    FragmentOp = "add"
	OpRemove FragmentOp = "remove"
	OpChange FragmentOp = "change"
)

// FragmentChange describes one fragment-level change. Before is nil for an
// add; After is nil for a remove; both are set for a change. The fragments are
// detached copies.
type FragmentChange struct {
	Key    string     `json:"key"`
	Op     FragmentOp `json:"op"`
	Before *Fragment  `json:"before,omitempty"`
	After  *Fragment  `json:"after,omitempty"`
}

// GenomeDiff is the difference from a to b: fragment changes (Changes, ordered
// by Key) and dependency changes (Manifest). An empty diff means the two genomes
// carry the same fragments and dependencies. Lineage differences are reflected
// in the content ID, not the diff.
type GenomeDiff struct {
	Changes  []FragmentChange `json:"changes"`
	Manifest []ManifestChange `json:"manifest,omitempty"`
}

// ManifestChange is one dependency change, identified by the fragment it backs
// (or its natural identity when unnamed). Before is nil for an add, After nil
// for a remove. The dependency is serialized as JSON.
type ManifestChange struct {
	Type   string          `json:"type"`
	Key    string          `json:"key"`
	Op     FragmentOp      `json:"op"`
	Before json.RawMessage `json:"before,omitempty"`
	After  json.RawMessage `json:"after,omitempty"`
}

// Empty reports whether the diff carries no fragment or manifest change.
func (d GenomeDiff) Empty() bool { return len(d.Changes) == 0 && len(d.Manifest) == 0 }

// Diff compares two genomes fragment by fragment, matching on Key. It is pure
// and does not require the genomes to be sealed; fragment content is compared
// canonically, so spec key order and whitespace do not create spurious changes.
// A nil genome is treated as having no fragments. Fragments are assumed to
// have unique keys (a sealed genome guarantees this); on duplicate keys the
// last fragment for a key wins.
func Diff(a, b *Genome) GenomeDiff {
	af := indexFragments(a)
	bf := indexFragments(b)
	keys := make([]string, 0, len(af)+len(bf))
	seen := make(map[string]struct{}, len(af)+len(bf))
	for k := range af {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	for k := range bf {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	var changes []FragmentChange
	for _, k := range keys {
		before, inA := af[k]
		after, inB := bf[k]
		switch {
		case inA && !inB:
			changes = append(changes, FragmentChange{Key: k, Op: OpRemove, Before: cloneFragment(&before)})
		case !inA && inB:
			changes = append(changes, FragmentChange{Key: k, Op: OpAdd, After: cloneFragment(&after)})
		case inA && inB && !fragmentEqual(&before, &after):
			changes = append(changes, FragmentChange{Key: k, Op: OpChange, Before: cloneFragment(&before), After: cloneFragment(&after)})
		}
	}
	return GenomeDiff{Changes: changes, Manifest: manifestDiff(a, b)}
}

// Hash returns a stable hex digest of the change set, for provenance entries
// that record a derive or rollback. It is independent of fragment spec key
// order and whitespace.
func (d GenomeDiff) Hash() (string, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return "", fmt.Errorf("genome: marshal diff: %w", err)
	}
	canon, err := canonicalJSON(raw)
	if err != nil {
		return "", fmt.Errorf("genome: canonicalize diff: %w", err)
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

func indexFragments(g *Genome) map[string]Fragment {
	out := make(map[string]Fragment)
	if g == nil {
		return out
	}
	for _, f := range g.Fragments {
		out[f.Key] = f
	}
	return out
}

func fragmentEqual(a, b *Fragment) bool {
	ca, err := canonicalFragment(a)
	if err != nil {
		return false
	}
	cb, err := canonicalFragment(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

func canonicalFragment(f *Fragment) ([]byte, error) {
	n := *f
	if len(n.Spec) == 0 {
		n.Spec = nil // an empty Spec marshals as null, like a nil one
	}
	raw, err := json.Marshal(&n)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(raw)
}

func cloneFragment(f *Fragment) *Fragment {
	c := *f
	c.Spec = slices.Clone(f.Spec)
	if len(c.Spec) == 0 {
		c.Spec = nil
	}
	c.Capability.Effects = slices.Clone(f.Capability.Effects)
	c.Capability.Resources = slices.Clone(f.Capability.Resources)
	return &c
}

// ChangedKeys returns every key a derive/rollback changed: fragment keys plus
// type-qualified manifest pseudo-keys (ManifestKeyPrefix + type + "." + the key
// the dependency is identified by), sorted and deduplicated. Callers can pass it straight to ProvenanceEntry.
// ChangedKeys instead of writing keys by hand.
func (d GenomeDiff) ChangedKeys() []string {
	var keys []string
	for _, c := range d.Changes {
		keys = append(keys, c.Key)
	}
	for _, m := range d.Manifest {
		keys = append(keys, ManifestKeyPrefix+m.Type+"."+m.Key)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

func modelKey(d *ModelDep) string {
	if d.Fragment != "" {
		return d.Fragment
	}
	return d.Provider
}

func toolKey(d *ToolDep) string {
	if d.Fragment != "" {
		return d.Fragment
	}
	return d.Kind + "/" + d.Name
}

func skillKey(d *SkillDep) string {
	if d.Fragment != "" {
		return d.Fragment
	}
	return d.Name
}

func middlewareKey(d *MiddlewareDep) string {
	if d.Fragment != "" {
		return d.Fragment
	}
	return d.Key
}

// manifestDiff compares the dependency manifests of two genomes, matching each
// dependency by the fragment it backs (or its natural identity when unnamed).
func manifestDiff(a, b *Genome) []ManifestChange {
	var am, bm DependencyManifest
	if a != nil {
		am = a.Manifest
	}
	if b != nil {
		bm = b.Manifest
	}
	var out []ManifestChange
	diffDeps("model", am.Models, bm.Models, modelKey, &out)
	diffDeps("tool", am.Tools, bm.Tools, toolKey, &out)
	diffDeps("skill", am.Skills, bm.Skills, skillKey, &out)
	diffDeps("middleware", am.Middleware, bm.Middleware, middlewareKey, &out)
	slices.SortFunc(out, func(x, y ManifestChange) int {
		if c := strings.Compare(x.Type, y.Type); c != 0 {
			return c
		}
		return strings.Compare(x.Key, y.Key)
	})
	return out
}

func diffDeps[T any](depType string, a, b []T, key func(*T) string, out *[]ManifestChange) {
	am := make(map[string]T, len(a))
	for i := range a {
		am[key(&a[i])] = a[i]
	}
	bm := make(map[string]T, len(b))
	for i := range b {
		bm[key(&b[i])] = b[i]
	}
	keys := make([]string, 0, len(am)+len(bm))
	seen := make(map[string]struct{}, len(am)+len(bm))
	for k := range am {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	for k := range bm {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		before, inA := am[k]
		after, inB := bm[k]
		switch {
		case inA && !inB:
			bj, _ := json.Marshal(before)
			*out = append(*out, ManifestChange{Type: depType, Key: k, Op: OpRemove, Before: bj})
		case !inA && inB:
			aj, _ := json.Marshal(after)
			*out = append(*out, ManifestChange{Type: depType, Key: k, Op: OpAdd, After: aj})
		case inA && inB:
			bj, _ := json.Marshal(before)
			aj, _ := json.Marshal(after)
			if !bytes.Equal(bj, aj) {
				*out = append(*out, ManifestChange{Type: depType, Key: k, Op: OpChange, Before: bj, After: aj})
			}
		}
	}
}
