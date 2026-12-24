// Package genome reifies an agent's behavior determinants into a versioned,
// content-addressed descriptor with fragment-level diff and a Parent lineage link.
//
// It is the substrate for the self-evolving-agent RFC (#306). Slice 1 delivers
// "git for agent behavior": a typed Genome, deterministic content addressing,
// and Diff. There is no evolution, flow-type checking, promotion gate, or
// memory evolution here; the capability skeleton is present as a typed
// structure that a later flow-type system will check. A Genome is configuration
// (what determines behavior); runtime conversation state lives separately in
// agent.AgentState and is never genome content.
//
// This package is Experimental; see STABILITY.md.
package genome

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// SchemaVersion is the genome wire schema. It is independent of the
// agent.AgentState checkpoint schema; loaders gate on it and refuse a genome
// whose schema they do not understand.
const SchemaVersion = 1

// ManifestKeyPrefix reserves the namespace for manifest pseudo-keys used by
// ChangedKeys/Blame attribution. A fragment Key may not start with it, so a
// fragment key and a manifest pseudo-key can never collide.
const ManifestKeyPrefix = "manifest."

var (
	// ErrSchema indicates an unsupported genome schema version.
	ErrSchema = errors.New("genome: unsupported schema version")
	// ErrCorruptGenome indicates content that does not match its declared ID.
	ErrCorruptGenome = errors.New("genome: content does not match its ID")
	// ErrMalformed indicates a structurally invalid genome (empty or duplicate
	// fragment key, unknown kind, or invalid spec JSON).
	ErrMalformed = errors.New("genome: malformed genome")
)

// FragmentKind classifies a behavior determinant. The kind selects how a later
// Capture/Express interprets Spec; the substrate treats Spec as opaque content.
type FragmentKind string

const (
	KindPrompt     FragmentKind = "prompt"
	KindModel      FragmentKind = "model"
	KindTool       FragmentKind = "tool"
	KindSkill      FragmentKind = "skill"
	KindMiddleware FragmentKind = "middleware"
	KindConfig     FragmentKind = "config"
	KindPermission FragmentKind = "permission"
	KindRouting    FragmentKind = "routing"
	KindKnob       FragmentKind = "knob"
)

func (k FragmentKind) valid() bool {
	switch k {
	case KindPrompt, KindModel, KindTool, KindSkill, KindMiddleware,
		KindConfig, KindPermission, KindRouting, KindKnob:
		return true
	default:
		return false
	}
}

// Effect is a coarse capability effect class. It is the typed structure a later
// flow-type system (#306 item 2) reasons about; slice 1 records it but does not
// enforce flow safety.
type Effect string

const (
	EffectReadOnly           Effect = "read_only"
	EffectLocalWrite         Effect = "local_write"
	EffectNetwork            Effect = "network"
	EffectExternalSideEffect Effect = "external_side_effect"
	EffectPrivileged         Effect = "privileged"
)

func (e Effect) valid() bool {
	switch e {
	case EffectReadOnly, EffectLocalWrite, EffectNetwork, EffectExternalSideEffect, EffectPrivileged:
		return true
	default:
		return false
	}
}

// CapabilityDesc describes a fragment's effects and the resources it touches.
// Slice 1 hashes it as part of the fragment content; flow labels and
// declassification rules arrive with item 2.
type CapabilityDesc struct {
	Effects   []Effect `json:"effects,omitempty"`
	Resources []string `json:"resources,omitempty"`
}

// Fragment is one behavior determinant, identified by a stable Key. Spec is
// kind-specific serializable content; the substrate does not interpret it.
type Fragment struct {
	Key        string          `json:"key"`
	Kind       FragmentKind    `json:"kind"`
	Capability CapabilityDesc  `json:"capability"`
	Spec       json.RawMessage `json:"spec"`
}

// ModelDep names a model dependency by provider, a hash of its configuration,
// and an optional model-card version.
type ModelDep struct {
	Provider    string `json:"provider"`
	ConfigHash  string `json:"config_hash"`
	CardVersion string `json:"card_version,omitempty"`
	Fragment    string `json:"fragment,omitempty"`
}

// ToolDep names a tool dependency. Kind is "builtin", "mcp", or "custom".
// Custom identity is name-only unless the host supplies ImplVersion.
type ToolDep struct {
	Kind          string `json:"kind"`
	Name          string `json:"name"`
	ConfigHash    string `json:"config_hash,omitempty"`
	ServerRef     string `json:"server_ref,omitempty"`
	ServerVersion string `json:"server_version,omitempty"`
	ImplVersion   string `json:"impl_version,omitempty"`
	Fragment      string `json:"fragment,omitempty"`
}

// SkillDep names a skill by the content hash of its frontmatter and markdown.
type SkillDep struct {
	Name        string `json:"name"`
	ContentHash string `json:"content_hash"`
	Fragment    string `json:"fragment,omitempty"`
}

// MiddlewareDep names a middleware by key, a configuration hash, and optional
// version tags.
type MiddlewareDep struct {
	Key         string `json:"key"`
	ConfigHash  string `json:"config_hash,omitempty"`
	Version     string `json:"version,omitempty"`
	ImplVersion string `json:"impl_version,omitempty"`
	Fragment    string `json:"fragment,omitempty"`
}

// DependencyManifest records the external identities a genome depends on. It
// participates in the content address, so a dependency-version change yields a
// new ID even when fragment content is unchanged.
type DependencyManifest struct {
	Models     []ModelDep      `json:"models,omitempty"`
	Tools      []ToolDep       `json:"tools,omitempty"`
	Skills     []SkillDep      `json:"skills,omitempty"`
	Middleware []MiddlewareDep `json:"middleware,omitempty"`
}

// Genome is a versioned, content-addressed behavior descriptor. ID addresses
// the behavior content (SchemaVersion, Fragments, Manifest); Parent, Created,
// and Actor are lineage and provenance metadata recorded on the genome but
// excluded from the address, so identical effective behavior with identical
// dependency versions yields an identical ID regardless of who captured it or
// when. A Genome is immutable once sealed; derivation produces a new genome.
type Genome struct {
	SchemaVersion int                `json:"schema_version"`
	ID            string             `json:"id"`
	Parent        string             `json:"parent,omitempty"`
	Created       time.Time          `json:"created"`
	Actor         string             `json:"actor,omitempty"`
	Fragments     []Fragment         `json:"fragments"`
	Manifest      DependencyManifest `json:"manifest"`
}

// content is the canonical projection the ID addresses: behavior determinants
// only, with lineage and provenance metadata excluded.
type content struct {
	SchemaVersion int                `json:"schema_version"`
	Fragments     []Fragment         `json:"fragments"`
	Manifest      DependencyManifest `json:"manifest"`
}

// Seal validates well-formedness, normalizes fragment and manifest order, and
// computes the content ID, returning a sealed copy. It does not invent
// provenance: Parent, Created, and Actor are preserved as given. The returned
// genome is detached from the input.
func Seal(g *Genome) (*Genome, error) {
	if g == nil {
		return nil, fmt.Errorf("%w: nil genome", ErrMalformed)
	}
	if g.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%w: %d", ErrSchema, g.SchemaVersion)
	}
	if err := validateFragments(g.Fragments); err != nil {
		return nil, err
	}
	if err := validateManifest(&g.Manifest, fragmentKeySet(g.Fragments)); err != nil {
		return nil, err
	}
	out := *g
	out.Fragments = normalizedFragments(g.Fragments)
	out.Manifest = normalizedManifest(&g.Manifest)
	id, err := computeID(&out)
	if err != nil {
		return nil, err
	}
	out.ID = id
	return &out, nil
}

// Validate checks schema and structural well-formedness without recomputing
// the ID. Use VerifyID to also detect content tampering.
func Validate(g *Genome) error {
	if g == nil {
		return fmt.Errorf("%w: nil genome", ErrMalformed)
	}
	if g.SchemaVersion != SchemaVersion {
		return fmt.Errorf("%w: %d", ErrSchema, g.SchemaVersion)
	}
	if err := validateFragments(g.Fragments); err != nil {
		return err
	}
	return validateManifest(&g.Manifest, fragmentKeySet(g.Fragments))
}

// VerifyID recomputes the content address and reports ErrCorruptGenome when it
// differs from the declared ID. It also validates schema and well-formedness.
func VerifyID(g *Genome) error {
	if err := Validate(g); err != nil {
		return err
	}
	id, err := computeID(g)
	if err != nil {
		return err
	}
	if id != g.ID {
		return fmt.Errorf("%w: declared %s, computed %s", ErrCorruptGenome, g.ID, id)
	}
	return nil
}

func validateFragments(frags []Fragment) error {
	seen := make(map[string]struct{}, len(frags))
	for i := range frags {
		f := &frags[i]
		if strings.TrimSpace(f.Key) == "" {
			return fmt.Errorf("%w: fragment %d has an empty key", ErrMalformed, i)
		}
		if strings.HasPrefix(f.Key, ManifestKeyPrefix) {
			return fmt.Errorf("%w: fragment key %q uses the reserved %q prefix", ErrMalformed, f.Key, ManifestKeyPrefix)
		}
		if _, dup := seen[f.Key]; dup {
			return fmt.Errorf("%w: duplicate fragment key %q", ErrMalformed, f.Key)
		}
		seen[f.Key] = struct{}{}
		if !f.Kind.valid() {
			return fmt.Errorf("%w: fragment %q has unknown kind %q", ErrMalformed, f.Key, f.Kind)
		}
		for _, eff := range f.Capability.Effects {
			if !eff.valid() {
				return fmt.Errorf("%w: fragment %q has unknown effect %q", ErrMalformed, f.Key, eff)
			}
		}
		if len(f.Spec) != 0 && !json.Valid(f.Spec) {
			return fmt.Errorf("%w: fragment %q spec is not valid JSON", ErrMalformed, f.Key)
		}
		if len(f.Spec) != 0 {
			if err := rejectDuplicateKeys(f.Spec); err != nil {
				return fmt.Errorf("%w: fragment %q spec: %w", ErrMalformed, f.Key, err)
			}
			if err := rejectInvalidUnicode(f.Spec); err != nil {
				return fmt.Errorf("%w: fragment %q spec: %w", ErrMalformed, f.Key, err)
			}
		}
	}
	return nil
}

// validateManifest rejects two dependencies of one type that name the same
// fragment, so a manifest pseudo-key uniquely identifies a dependency change.
// An empty Fragment is allowed (the dependency is then keyed by its natural
// identity); naming the fragment is recommended for unique attribution.
func fragmentKeySet(frags []Fragment) map[string]struct{} {
	m := make(map[string]struct{}, len(frags))
	for _, f := range frags {
		m[f.Key] = struct{}{}
	}
	return m
}

// validateManifest rejects two dependencies of one type that share the key Diff
// uses (so Diff never collapses distinct dependencies), and a Fragment that names
// no fragment in the genome (so a typo is caught). An unnamed dependency is keyed
// by its natural identity; callers must name dependencies that would collide.
func validateManifest(m *DependencyManifest, fragmentKeys map[string]struct{}) error {
	check := func(depType string, n int, key func(int) string, frag func(int) string) error {
		seen := make(map[string]struct{}, n)
		for i := 0; i < n; i++ {
			k := key(i)
			if _, dup := seen[k]; dup {
				return fmt.Errorf("%w: two %s dependencies share key %q; name them with Fragment", ErrMalformed, depType, k)
			}
			seen[k] = struct{}{}
			if f := frag(i); f != "" {
				if _, ok := fragmentKeys[f]; !ok {
					return fmt.Errorf("%w: %s dependency names unknown fragment %q", ErrMalformed, depType, f)
				}
			}
		}
		return nil
	}
	if err := check("model", len(m.Models), func(i int) string { return modelKey(&m.Models[i]) }, func(i int) string { return m.Models[i].Fragment }); err != nil {
		return err
	}
	if err := check("tool", len(m.Tools), func(i int) string { return toolKey(&m.Tools[i]) }, func(i int) string { return m.Tools[i].Fragment }); err != nil {
		return err
	}
	if err := check("skill", len(m.Skills), func(i int) string { return skillKey(&m.Skills[i]) }, func(i int) string { return m.Skills[i].Fragment }); err != nil {
		return err
	}
	if err := check("middleware", len(m.Middleware), func(i int) string { return middlewareKey(&m.Middleware[i]) }, func(i int) string { return m.Middleware[i].Fragment }); err != nil {
		return err
	}
	return nil
}

// rejectInvalidUnicode rejects raw bytes that are not valid UTF-8 and JSON
// strings carrying an unpaired \u surrogate. encoding/json accepts an unpaired
// surrogate and replaces it with U+FFFD on decode, so two distinct specs would
// otherwise canonicalize to the same content address.
func rejectInvalidUnicode(raw []byte) error {
	if !utf8.Valid(raw) {
		return errors.New("invalid UTF-8")
	}
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			inString = false
			continue
		}
		if c != '\\' || i+1 >= len(raw) {
			continue
		}
		if raw[i+1] != 'u' {
			i++ // escaped character (e.g. \\ or \"); not a unicode escape
			continue
		}
		if i+6 > len(raw) {
			return errors.New("truncated \\u escape")
		}
		cu, ok := parseHex4(raw[i+2 : i+6])
		if !ok {
			return errors.New("invalid \\u escape")
		}
		switch {
		case cu >= 0xD800 && cu <= 0xDBFF:
			if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return errors.New("unpaired high surrogate")
			}
			lo, ok := parseHex4(raw[i+8 : i+12])
			if !ok || lo < 0xDC00 || lo > 0xDFFF {
				return errors.New("unpaired high surrogate")
			}
			i += 11
		case cu >= 0xDC00 && cu <= 0xDFFF:
			return errors.New("unpaired low surrogate")
		default:
			i += 5
		}
	}
	return nil
}

func parseHex4(b []byte) (rune, bool) {
	var v rune
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

// computeID hashes the canonical content projection. Fragment and manifest
// order is normalized first, so the address is independent of input ordering.
func computeID(g *Genome) (string, error) {
	c := content{
		SchemaVersion: g.SchemaVersion,
		Fragments:     normalizedFragments(g.Fragments),
		Manifest:      normalizedManifest(&g.Manifest),
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("genome: marshal content: %w", err)
	}
	canon, err := canonicalJSON(raw)
	if err != nil {
		return "", fmt.Errorf("genome: canonicalize content: %w", err)
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// canonicalJSON re-encodes JSON with sorted object keys and no insignificant
// whitespace. Numbers are preserved verbatim (UseNumber) so large integers do
// not lose precision through a float64 round trip.
func canonicalJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		if err == nil {
			return nil, errors.New("trailing data after JSON value")
		}
		return nil, err
	}
	return json.Marshal(v)
}

func normalizedFragments(frags []Fragment) []Fragment {
	out := cloneNonNil(frags)
	slices.SortFunc(out, func(a, b Fragment) int { return strings.Compare(a.Key, b.Key) })
	for i := range out {
		out[i].Spec = canonicalSpec(out[i].Spec)
		out[i].Capability.Effects = slices.Clone(out[i].Capability.Effects)
		out[i].Capability.Resources = slices.Clone(out[i].Capability.Resources)
	}
	return out
}

// canonicalSpec normalizes a fragment spec's JSON so key order and whitespace
// do not affect the address. An empty spec stays empty; invalid JSON is left
// untouched here and rejected by validateFragments.
func canonicalSpec(spec json.RawMessage) json.RawMessage {
	if len(spec) == 0 {
		return nil
	}
	canon, err := canonicalJSON(spec)
	if err != nil {
		return slices.Clone(spec)
	}
	return canon
}

func normalizedManifest(m *DependencyManifest) DependencyManifest {
	out := DependencyManifest{
		Models:     cloneNonNil(m.Models),
		Tools:      cloneNonNil(m.Tools),
		Skills:     cloneNonNil(m.Skills),
		Middleware: cloneNonNil(m.Middleware),
	}
	slices.SortFunc(out.Models, func(a, b ModelDep) int {
		if c := strings.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		if c := strings.Compare(a.ConfigHash, b.ConfigHash); c != 0 {
			return c
		}
		if c := strings.Compare(a.CardVersion, b.CardVersion); c != 0 {
			return c
		}
		return strings.Compare(a.Fragment, b.Fragment)
	})
	slices.SortFunc(out.Tools, func(a, b ToolDep) int {
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := strings.Compare(a.ConfigHash, b.ConfigHash); c != 0 {
			return c
		}
		if c := strings.Compare(a.ServerRef, b.ServerRef); c != 0 {
			return c
		}
		if c := strings.Compare(a.ServerVersion, b.ServerVersion); c != 0 {
			return c
		}
		if c := strings.Compare(a.ImplVersion, b.ImplVersion); c != 0 {
			return c
		}
		return strings.Compare(a.Fragment, b.Fragment)
	})
	slices.SortFunc(out.Skills, func(a, b SkillDep) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := strings.Compare(a.ContentHash, b.ContentHash); c != 0 {
			return c
		}
		return strings.Compare(a.Fragment, b.Fragment)
	})
	slices.SortFunc(out.Middleware, func(a, b MiddlewareDep) int {
		if c := strings.Compare(a.Key, b.Key); c != 0 {
			return c
		}
		if c := strings.Compare(a.ConfigHash, b.ConfigHash); c != 0 {
			return c
		}
		if c := strings.Compare(a.Version, b.Version); c != 0 {
			return c
		}
		if c := strings.Compare(a.ImplVersion, b.ImplVersion); c != 0 {
			return c
		}
		return strings.Compare(a.Fragment, b.Fragment)
	})
	return out
}

// cloneNonNil clones a slice, mapping nil to an empty non-nil slice so a nil
// and an empty list normalize to the same content address.
func cloneNonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return slices.Clone(s)
}

// rejectDuplicateKeys reports an error when any object in raw repeats a key.
// encoding/json keeps the last value for a repeated key, so two specs that
// differ only in a shadowed key would otherwise share a content address.
func rejectDuplicateKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type frame struct {
		object    bool
		keys      map[string]struct{}
		expectKey bool
	}
	var stack []frame
	markValue := func() {
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].expectKey = true
		}
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, frame{object: true, keys: make(map[string]struct{}), expectKey: true})
			case '[':
				stack = append(stack, frame{})
			case '}', ']':
				stack = stack[:len(stack)-1]
				markValue()
			}
		case string:
			if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].expectKey {
				if _, dup := stack[n-1].keys[t]; dup {
					return fmt.Errorf("duplicate object key %q", t)
				}
				stack[n-1].keys[t] = struct{}{}
				stack[n-1].expectKey = false
			} else {
				markValue()
			}
		default:
			markValue()
		}
	}
}
