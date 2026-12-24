package genome

import (
	"encoding/json"
	"testing"
)

func TestDiffAddRemoveChange(t *testing.T) {
	a := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		promptFragment("system_prompt", "old"),
		promptFragment("removed", "gone"),
	}}
	b := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		promptFragment("system_prompt", "new"),
		promptFragment("added", "here"),
	}}
	d := Diff(a, b)
	if len(d.Changes) != 3 {
		t.Fatalf("changes = %+v, want 3", d.Changes)
	}
	byKey := map[string]FragmentChange{}
	for _, c := range d.Changes {
		byKey[c.Key] = c
	}
	if c := byKey["added"]; c.Op != OpAdd || c.Before != nil || c.After == nil {
		t.Fatalf("added = %+v", c)
	}
	if c := byKey["removed"]; c.Op != OpRemove || c.Before == nil || c.After != nil {
		t.Fatalf("removed = %+v", c)
	}
	if c := byKey["system_prompt"]; c.Op != OpChange || c.Before == nil || c.After == nil {
		t.Fatalf("changed = %+v", c)
	}
	// Deterministic order by Key.
	if d.Changes[0].Key != "added" || d.Changes[1].Key != "removed" || d.Changes[2].Key != "system_prompt" {
		t.Fatalf("changes not ordered by key: %+v", d.Changes)
	}
}

func TestDiffEmptyForIdentical(t *testing.T) {
	g := sampleGenome()
	if d := Diff(g, g); !d.Empty() {
		t.Fatalf("identical genomes diff = %+v, want empty", d.Changes)
	}
	if d := Diff(nil, nil); !d.Empty() {
		t.Fatalf("nil genomes diff = %+v, want empty", d.Changes)
	}
}

func TestDiffIgnoresSpecKeyOrder(t *testing.T) {
	a := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "tool", Kind: KindTool, Spec: json.RawMessage(`{"name":"bash","kind":"builtin"}`)},
	}}
	b := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "tool", Kind: KindTool, Spec: json.RawMessage(`{"kind":"builtin","name":"bash"}`)},
	}}
	if d := Diff(a, b); !d.Empty() {
		t.Fatalf("spec key order created a spurious change: %+v", d.Changes)
	}
}

func TestDiffDetectsCapabilityChange(t *testing.T) {
	a := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "tool", Kind: KindTool, Capability: CapabilityDesc{Effects: []Effect{EffectReadOnly}}},
	}}
	b := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "tool", Kind: KindTool, Capability: CapabilityDesc{Effects: []Effect{EffectNetwork}}},
	}}
	d := Diff(a, b)
	if len(d.Changes) != 1 || d.Changes[0].Op != OpChange {
		t.Fatalf("capability change not detected: %+v", d.Changes)
	}
}

func TestDiffHashStable(t *testing.T) {
	a := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("p", "old")}}
	b := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("p", "new")}}
	h1, err := Diff(a, b).Hash()
	if err != nil || len(h1) != 64 {
		t.Fatalf("Hash = %q (%v)", h1, err)
	}
	h2, err := Diff(a, b).Hash()
	if err != nil || h1 != h2 {
		t.Fatalf("Hash not stable: %q vs %q (%v)", h1, h2, err)
	}
	h3, err := Diff(a, a).Hash()
	if err != nil || h3 == h1 {
		t.Fatalf("empty diff hash should differ from a real change: %q vs %q", h3, h1)
	}
}

func TestDiffDetached(t *testing.T) {
	a := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("p", "old")}}
	b := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("p", "new")}}
	d := Diff(a, b)
	d.Changes[0].Before.Spec = json.RawMessage(`{"text":"mutated"}`)
	if string(a.Fragments[0].Spec) == `{"text":"mutated"}` {
		t.Fatal("Diff result aliases source genome")
	}
}

func TestDiffManifestSection(t *testing.T) {
	a := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("p", "same")},
		Manifest: DependencyManifest{Models: []ModelDep{{Provider: "openai", ConfigHash: "c", CardVersion: "v1", Fragment: "model.primary"}}}}
	b := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("p", "same")},
		Manifest: DependencyManifest{Models: []ModelDep{{Provider: "openai", ConfigHash: "c", CardVersion: "v2", Fragment: "model.primary"}}}}
	d := Diff(a, b)
	if len(d.Changes) != 0 {
		t.Fatalf("fragment diff should be empty for a manifest-only change: %+v", d.Changes)
	}
	if d.Empty() {
		t.Fatal("manifest-only change reported as empty diff")
	}
	if len(d.Manifest) != 1 || d.Manifest[0].Type != "model" || d.Manifest[0].Key != "model.primary" || d.Manifest[0].Op != OpChange {
		t.Fatalf("manifest change = %+v", d.Manifest)
	}
	keys := d.ChangedKeys()
	if len(keys) != 1 || keys[0] != "manifest.model.model.primary" {
		t.Fatalf("ChangedKeys = %v, want [manifest.model.primary]", keys)
	}
}

func TestDiffHashIncludesManifest(t *testing.T) {
	base := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{Models: []ModelDep{{Provider: "openai", CardVersion: "v1", Fragment: "model.primary"}}}}
	b1 := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{Models: []ModelDep{{Provider: "openai", CardVersion: "v2", Fragment: "model.primary"}}}}
	b2 := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{Models: []ModelDep{{Provider: "openai", CardVersion: "v3", Fragment: "model.primary"}}}}
	h1, _ := Diff(base, b1).Hash()
	h2, _ := Diff(base, b2).Hash()
	empty, _ := Diff(base, base).Hash()
	if h1 == h2 || h1 == empty {
		t.Fatalf("manifest-only diffs must have distinct, non-empty hashes: %s %s %s", h1, h2, empty)
	}
}

func TestDiffChangedKeysMixed(t *testing.T) {
	a := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("system_prompt", "old")},
		Manifest: DependencyManifest{Tools: []ToolDep{{Kind: "builtin", Name: "bash", ConfigHash: "t1", Fragment: "tool.bash"}}}}
	b := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("system_prompt", "new")},
		Manifest: DependencyManifest{Tools: []ToolDep{{Kind: "builtin", Name: "bash", ConfigHash: "t2", Fragment: "tool.bash"}}}}
	keys := Diff(a, b).ChangedKeys()
	want := []string{"manifest.tool.tool.bash", "system_prompt"}
	if len(keys) != 2 || keys[0] != want[0] || keys[1] != want[1] {
		t.Fatalf("ChangedKeys = %v, want %v", keys, want)
	}
}

func TestDiffManifestNamedPrimaryFallback(t *testing.T) {
	// Two models from one provider, distinguished by the fragment they back.
	a := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{Models: []ModelDep{
		{Provider: "openai", ConfigHash: "c", Fragment: "model.primary"},
		{Provider: "openai", ConfigHash: "c", Fragment: "model.fallback"},
	}}}
	b := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{Models: []ModelDep{
		{Provider: "openai", ConfigHash: "c", Fragment: "model.primary"},
		{Provider: "openai", ConfigHash: "c2", Fragment: "model.fallback"},
	}}}
	d := Diff(a, b)
	if len(d.Manifest) != 1 || d.Manifest[0].Key != "model.fallback" {
		t.Fatalf("named primary/fallback diff = %+v, want only model.fallback changed", d.Manifest)
	}
}

func TestChangedKeysCrossType(t *testing.T) {
	a := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{
		Skills:     []SkillDep{{Name: "search", ContentHash: "a"}},
		Middleware: []MiddlewareDep{{Key: "search", ConfigHash: "a"}}}}
	b := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{
		Skills:     []SkillDep{{Name: "search", ContentHash: "b"}},
		Middleware: []MiddlewareDep{{Key: "search", ConfigHash: "b"}}}}
	keys := Diff(a, b).ChangedKeys()
	want := []string{"manifest.middleware.search", "manifest.skill.search"}
	if len(keys) != 2 || keys[0] != want[0] || keys[1] != want[1] {
		t.Fatalf("ChangedKeys = %v, want %v (type-qualified, no cross-type collision)", keys, want)
	}
}
