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
