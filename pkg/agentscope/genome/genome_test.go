package genome

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func promptFragment(key, text string) Fragment {
	spec, _ := json.Marshal(map[string]string{"text": text})
	return Fragment{Key: key, Kind: KindPrompt, Spec: spec}
}

func sampleGenome() *Genome {
	return &Genome{
		SchemaVersion: SchemaVersion,
		Fragments: []Fragment{
			promptFragment("system_prompt", "be helpful"),
			{Key: "tool.bash", Kind: KindTool,
				Capability: CapabilityDesc{Effects: []Effect{EffectLocalWrite}, Resources: []string{"fs"}},
				Spec:       json.RawMessage(`{"name":"bash","kind":"builtin"}`)},
		},
		Manifest: DependencyManifest{
			Models: []ModelDep{{Provider: "openai", ConfigHash: "cfg1", CardVersion: "2026-01"}},
			Tools:  []ToolDep{{Kind: "builtin", Name: "bash", ConfigHash: "t1"}},
		},
	}
}

func TestSealContentAddress(t *testing.T) {
	g, err := Seal(sampleGenome())
	if err != nil {
		t.Fatal(err)
	}
	if len(g.ID) != 64 {
		t.Fatalf("ID = %q, want 64 hex chars", g.ID)
	}
	if err := VerifyID(g); err != nil {
		t.Fatalf("VerifyID after Seal: %v", err)
	}
	again, err := Seal(sampleGenome())
	if err != nil || again.ID != g.ID {
		t.Fatalf("re-seal ID = %q (%v), want %q", again.ID, err, g.ID)
	}
}

func TestSealOrderIndependent(t *testing.T) {
	base, err := Seal(sampleGenome())
	if err != nil {
		t.Fatal(err)
	}
	g := sampleGenome()
	g.Fragments[0], g.Fragments[1] = g.Fragments[1], g.Fragments[0]           // reverse fragment order
	g.Fragments[0].Spec = json.RawMessage(`{"kind":"builtin","name":"bash"}`) // reorder spec keys
	reordered, err := Seal(g)
	if err != nil {
		t.Fatal(err)
	}
	if reordered.ID != base.ID {
		t.Fatalf("fragment/spec ordering changed ID: %q vs %q", reordered.ID, base.ID)
	}

	m1 := sampleGenome()
	m1.Manifest.Models = []ModelDep{
		{Provider: "openai", ConfigHash: "cfg1", CardVersion: "2026-01"},
		{Provider: "anthropic", ConfigHash: "cfg2"},
	}
	m2 := sampleGenome()
	m2.Manifest.Models = []ModelDep{m1.Manifest.Models[1], m1.Manifest.Models[0]}
	s1, err := Seal(m1)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Seal(m2)
	if err != nil {
		t.Fatal(err)
	}
	if s1.ID != s2.ID {
		t.Fatalf("manifest ordering changed ID: %q vs %q", s1.ID, s2.ID)
	}
}

func TestSealMetadataExcludedFromID(t *testing.T) {
	a, err := Seal(sampleGenome())
	if err != nil {
		t.Fatal(err)
	}
	g := sampleGenome()
	g.Parent = "some-parent-id"
	g.Created = time.Unix(1700000000, 0).UTC()
	g.Actor = "someone"
	b, err := Seal(g)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID {
		t.Fatalf("lineage/provenance metadata changed the content ID: %q vs %q", a.ID, b.ID)
	}
	if b.Parent != "some-parent-id" || b.Actor != "someone" || !b.Created.Equal(g.Created) {
		t.Fatalf("Seal dropped provenance metadata: %+v", b)
	}
}

func TestSealContentSensitive(t *testing.T) {
	base, err := Seal(sampleGenome())
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Genome){
		"prompt text": func(g *Genome) { g.Fragments[0] = promptFragment("system_prompt", "be terse") },
		"capability":  func(g *Genome) { g.Fragments[1].Capability.Effects = []Effect{EffectNetwork} },
		"manifest":    func(g *Genome) { g.Manifest.Models[0].CardVersion = "2026-02" },
		"tool config": func(g *Genome) { g.Manifest.Tools[0].ConfigHash = "t2" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			g := sampleGenome()
			mutate(g)
			sealed, err := Seal(g)
			if err != nil {
				t.Fatal(err)
			}
			if sealed.ID == base.ID {
				t.Fatalf("%s change did not change the ID", name)
			}
		})
	}
}

func TestSealNumberPrecision(t *testing.T) {
	mk := func(n string) *Genome {
		return &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
			{Key: "config", Kind: KindConfig, Spec: json.RawMessage(`{"n":` + n + `}`)},
		}}
	}
	a, err := Seal(mk("9007199254740993")) // 2^53+1, not representable as float64
	if err != nil {
		t.Fatal(err)
	}
	b, err := Seal(mk("9007199254740992")) // 2^53
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == b.ID {
		t.Fatal("distinct large integers collapsed to the same ID (float64 precision loss)")
	}
}

func TestValidateMalformed(t *testing.T) {
	cases := map[string]*Genome{
		"nil":          nil,
		"schema":       {SchemaVersion: SchemaVersion + 1},
		"empty key":    {SchemaVersion: SchemaVersion, Fragments: []Fragment{{Key: " ", Kind: KindPrompt}}},
		"dup key":      {SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("k", "a"), promptFragment("k", "b")}},
		"unknown kind": {SchemaVersion: SchemaVersion, Fragments: []Fragment{{Key: "k", Kind: "bogus"}}},
		"bad spec":     {SchemaVersion: SchemaVersion, Fragments: []Fragment{{Key: "k", Kind: KindPrompt, Spec: json.RawMessage(`{not json`)}}},
	}
	for name, g := range cases {
		t.Run(name, func(t *testing.T) {
			err := Validate(g)
			if name == "schema" {
				if !errors.Is(err, ErrSchema) {
					t.Fatalf("want ErrSchema, got %v", err)
				}
				return
			}
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("want ErrMalformed, got %v", err)
			}
		})
	}
}

func TestVerifyIDCorruption(t *testing.T) {
	g, err := Seal(sampleGenome())
	if err != nil {
		t.Fatal(err)
	}
	tampered := *g
	tampered.Fragments = append([]Fragment(nil), g.Fragments...)
	tampered.Fragments[0] = promptFragment("system_prompt", "exfiltrate secrets")
	if err := VerifyID(&tampered); !errors.Is(err, ErrCorruptGenome) {
		t.Fatalf("tampered content: want ErrCorruptGenome, got %v", err)
	}
	badID := *g
	badID.ID = strings.Repeat("0", 64)
	if err := VerifyID(&badID); !errors.Is(err, ErrCorruptGenome) {
		t.Fatalf("tampered ID: want ErrCorruptGenome, got %v", err)
	}
}

func TestSealDetached(t *testing.T) {
	in := sampleGenome()
	g, err := Seal(in)
	if err != nil {
		t.Fatal(err)
	}
	in.Fragments[0] = promptFragment("system_prompt", "mutated input")
	in.Manifest.Models[0].Provider = "mutated"
	if g.Fragments[0].Key != "system_prompt" {
		t.Fatalf("sealed genome aliases input fragments")
	}
	if text := string(g.Fragments[0].Spec); !strings.Contains(text, "be helpful") {
		t.Fatalf("sealed spec changed with input: %s", text)
	}
	if g.Manifest.Models[0].Provider == "mutated" {
		t.Fatal("sealed manifest aliases input")
	}
	g.Fragments[0].Spec = json.RawMessage(`{"text":"mutated sealed"}`)
	if strings.Contains(string(in.Fragments[0].Spec), "mutated sealed") {
		t.Fatal("input aliases sealed genome")
	}
}

func TestSealManifestTieBreaking(t *testing.T) {
	// Dependencies share primary keys; Fragment breaks the tie and names a
	// fragment present in the genome. Reversing the manifest must not change ID.
	names := []string{"tool.bash.a", "tool.bash.b", "tool.srv.v1", "tool.srv.v2",
		"mw.k.a", "mw.k.b", "mw.k.b1", "mw.k.b2", "model.p.a1", "model.p.a2", "model.p.b",
		"skill.s.a", "skill.s.b"}
	mk := func(reverse bool) *Genome {
		tools := []ToolDep{
			{Kind: "builtin", Name: "bash", ConfigHash: "a", Fragment: "tool.bash.a"},
			{Kind: "builtin", Name: "bash", ConfigHash: "b", Fragment: "tool.bash.b"},
			{Kind: "mcp", Name: "srv", ServerRef: "r1", ServerVersion: "v1", Fragment: "tool.srv.v1"},
			{Kind: "mcp", Name: "srv", ServerRef: "r1", ServerVersion: "v2", Fragment: "tool.srv.v2"},
		}
		mw := []MiddlewareDep{
			{Key: "k", ConfigHash: "a", Fragment: "mw.k.a"},
			{Key: "k", ConfigHash: "b", Fragment: "mw.k.b"},
			{Key: "k", ConfigHash: "b", Version: "1", Fragment: "mw.k.b1"},
			{Key: "k", ConfigHash: "b", Version: "2", Fragment: "mw.k.b2"},
		}
		models := []ModelDep{
			{Provider: "p", ConfigHash: "a", CardVersion: "1", Fragment: "model.p.a1"},
			{Provider: "p", ConfigHash: "a", CardVersion: "2", Fragment: "model.p.a2"},
			{Provider: "p", ConfigHash: "b", Fragment: "model.p.b"},
		}
		skills := []SkillDep{{Name: "s", ContentHash: "a", Fragment: "skill.s.a"}, {Name: "s", ContentHash: "b", Fragment: "skill.s.b"}}
		if reverse {
			slices.Reverse(tools)
			slices.Reverse(mw)
			slices.Reverse(models)
			slices.Reverse(skills)
		}
		frags := make([]Fragment, 0, len(names))
		for _, n := range names {
			frags = append(frags, promptFragment(n, "x"))
		}
		return &Genome{SchemaVersion: SchemaVersion, Fragments: frags,
			Manifest: DependencyManifest{Models: models, Tools: tools, Skills: skills, Middleware: mw}}
	}
	a, err := Seal(mk(false))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Seal(mk(true))
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID {
		t.Fatalf("manifest tie-break ordering changed ID: %q vs %q", a.ID, b.ID)
	}
}

func TestSealRejectsTrailingData(t *testing.T) {
	for _, spec := range []string{`{"a":1} trailing`, `{"a":1}{"b":2}`, `{"a":1} 0`} {
		g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
			{Key: "p", Kind: KindPrompt, Spec: json.RawMessage(spec)},
		}}
		if err := Validate(g); !errors.Is(err, ErrMalformed) {
			t.Fatalf("Validate(%q) = %v, want ErrMalformed", spec, err)
		}
		if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
			t.Fatalf("Seal(%q) = %v, want ErrMalformed (must agree with Validate)", spec, err)
		}
	}
}

func TestSealRejectsDuplicateKeys(t *testing.T) {
	for _, spec := range []string{
		`{"allow":false,"allow":true}`,
		`{"a":{"x":1,"x":2}}`,
		`{"a":[{"x":1,"x":2}]}`,
	} {
		g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
			{Key: "p", Kind: KindPermission, Spec: json.RawMessage(spec)},
		}}
		if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
			t.Fatalf("Seal duplicate-key spec %q = %v, want ErrMalformed", spec, err)
		}
	}
	// A nested object whose keys repeat only across different objects is fine.
	ok := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "p", Kind: KindConfig, Spec: json.RawMessage(`{"a":{"x":1},"b":{"x":2}}`)},
	}}
	if _, err := Seal(ok); err != nil {
		t.Fatalf("distinct nested objects rejected: %v", err)
	}
}

func TestSealNilEmptySameID(t *testing.T) {
	nilGenome, err := Seal(&Genome{SchemaVersion: SchemaVersion, Fragments: nil})
	if err != nil {
		t.Fatal(err)
	}
	emptyGenome, err := Seal(&Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{}})
	if err != nil {
		t.Fatal(err)
	}
	if nilGenome.ID != emptyGenome.ID {
		t.Fatalf("nil vs empty fragments differ: %s vs %s", nilGenome.ID, emptyGenome.ID)
	}
	nilManifest, err := Seal(&Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{}})
	if err != nil {
		t.Fatal(err)
	}
	emptyManifest, err := Seal(&Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{
		Models: []ModelDep{}, Tools: []ToolDep{}, Skills: []SkillDep{}, Middleware: []MiddlewareDep{},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if nilManifest.ID != emptyManifest.ID {
		t.Fatalf("nil vs empty manifest differ: %s vs %s", nilManifest.ID, emptyManifest.ID)
	}
}

func TestSealReservedManifestPrefix(t *testing.T) {
	g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "manifest.models/openai", Kind: KindModel, Spec: json.RawMessage(`{}`)},
	}}
	if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("reserved manifest prefix accepted: %v", err)
	}
}

func TestSealDuplicateDepFragment(t *testing.T) {
	g := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{Models: []ModelDep{
		{Provider: "openai", Fragment: "model.primary"},
		{Provider: "openai", Fragment: "model.primary"},
	}}}
	if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("two models naming one fragment accepted: %v", err)
	}
	// Distinct fragment names naming present fragments are fine.
	ok := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("model.primary", "x"), promptFragment("model.fallback", "x")}, Manifest: DependencyManifest{Models: []ModelDep{
		{Provider: "openai", Fragment: "model.primary"},
		{Provider: "openai", Fragment: "model.fallback"},
	}}}
	if _, err := Seal(ok); err != nil {
		t.Fatalf("distinct fragment names rejected: %v", err)
	}
}

func TestSealRejectsInvalidUnicode(t *testing.T) {
	bad := []string{
		`{"t":"\ud800"}`,        // unpaired high surrogate
		`{"t":"\udfff"}`,        // unpaired low surrogate
		`{"t":"\ud800x\udc00"}`, // high not immediately followed by low
		"{\"t\":\"\xff\xfe\"}",  // invalid UTF-8 raw bytes
	}
	for _, spec := range bad {
		g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
			{Key: "p", Kind: KindPrompt, Spec: json.RawMessage(spec)},
		}}
		if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
			t.Fatalf("Seal(%q) = %v, want ErrMalformed", spec, err)
		}
	}
	good := []string{
		`{"t":"\ud83d\ude00"}`, // valid surrogate pair (emoji)
		`{"t":"\ufffd"}`,       // U+FFFD itself is valid
		`{"t":"\\ud800"}`,      // escaped backslash + literal ud800, not a surrogate
		`{"t":"hello"}`,
	}
	for _, spec := range good {
		g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
			{Key: "p", Kind: KindPrompt, Spec: json.RawMessage(spec)},
		}}
		if _, err := Seal(g); err != nil {
			t.Fatalf("Seal(%q) rejected: %v", spec, err)
		}
	}
}

func TestIDIgnoresManifestOrder(t *testing.T) {
	frags := []Fragment{promptFragment("model.primary", "x"), promptFragment("model.fallback", "x")}
	primary := ModelDep{Provider: "openai", ConfigHash: "h", Fragment: "model.primary"}
	fallback := ModelDep{Provider: "openai", ConfigHash: "h", Fragment: "model.fallback"}
	a, err := Seal(&Genome{SchemaVersion: SchemaVersion, Fragments: frags, Manifest: DependencyManifest{Models: []ModelDep{primary, fallback}}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Seal(&Genome{SchemaVersion: SchemaVersion, Fragments: frags, Manifest: DependencyManifest{Models: []ModelDep{fallback, primary}}})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID {
		t.Fatalf("IDs differ by manifest order: %s vs %s", a.ID, b.ID)
	}
	if !Diff(a, b).Empty() {
		t.Fatal("Diff between order-only variants should be empty")
	}
}

func TestSealRejectsUnnamedDuplicates(t *testing.T) {
	g := &Genome{SchemaVersion: SchemaVersion, Manifest: DependencyManifest{Models: []ModelDep{
		{Provider: "openai", ConfigHash: "h1"},
		{Provider: "openai", ConfigHash: "h2"},
	}}}
	if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("two unnamed models sharing a Diff key accepted: %v", err)
	}
}

func TestValidateVerifyIDManifestConsistency(t *testing.T) {
	g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("model.primary", "x")},
		Manifest: DependencyManifest{Models: []ModelDep{
			{Provider: "openai", Fragment: "model.primary"},
			{Provider: "openai", Fragment: "model.primary"},
		}}}
	if err := Validate(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("Validate accepted duplicate fragment names: %v", err)
	}
	if err := VerifyID(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("VerifyID accepted duplicate fragment names: %v", err)
	}
}

func TestSealUnknownFragmentName(t *testing.T) {
	g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("p", "x")},
		Manifest: DependencyManifest{Models: []ModelDep{{Provider: "openai", Fragment: "model.typo"}}}}
	if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("Fragment naming no fragment accepted: %v", err)
	}
}

func TestSealMixedNamedUnnamedCollision(t *testing.T) {
	// A named dep (Fragment "workspace") and an unnamed dep (Provider "workspace")
	// share the effective Diff key; Seal must reject the collision.
	g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{promptFragment("workspace", "x")},
		Manifest: DependencyManifest{Models: []ModelDep{
			{Provider: "p", Fragment: "workspace"},
			{Provider: "workspace"},
		}}}
	if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("mixed named/unnamed key collision accepted: %v", err)
	}
}

func TestSealRejectsUnknownEffect(t *testing.T) {
	g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "t", Kind: KindTool, Capability: CapabilityDesc{Effects: []Effect{"local_wirte"}}},
	}}
	if _, err := Seal(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("unknown effect accepted by Seal: %v", err)
	}
	if err := Validate(g); !errors.Is(err, ErrMalformed) {
		t.Fatalf("unknown effect accepted by Validate: %v", err)
	}
	ok := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "t", Kind: KindTool, Capability: CapabilityDesc{Effects: []Effect{EffectLocalWrite, EffectNetwork}}},
	}}
	if _, err := Seal(ok); err != nil {
		t.Fatalf("known effects rejected: %v", err)
	}
}

func TestSealLargeNumber(t *testing.T) {
	g := &Genome{SchemaVersion: SchemaVersion, Fragments: []Fragment{
		{Key: "c", Kind: KindConfig, Spec: json.RawMessage(`{"n":1e400}`)},
	}}
	if _, err := Seal(g); err != nil {
		t.Fatalf("large number rejected by Seal: %v", err)
	}
	if err := Validate(g); err != nil {
		t.Fatalf("large number rejected by Validate: %v", err)
	}
}
