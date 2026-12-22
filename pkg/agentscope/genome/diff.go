package genome

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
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

// GenomeDiff is the fragment-level difference from a to b, ordered by Key. An
// empty Changes slice means the two genomes carry the same fragments. Manifest
// and lineage differences are not part of a fragment diff; they are reflected
// in the content ID.
type GenomeDiff struct {
	Changes []FragmentChange `json:"changes"`
}

// Empty reports whether the diff carries no fragment change.
func (d GenomeDiff) Empty() bool { return len(d.Changes) == 0 }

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
	return GenomeDiff{Changes: changes}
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
	raw, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(raw)
}

func cloneFragment(f *Fragment) *Fragment {
	c := *f
	c.Spec = slices.Clone(f.Spec)
	c.Capability.Effects = slices.Clone(f.Capability.Effects)
	c.Capability.Resources = slices.Clone(f.Capability.Resources)
	return &c
}
