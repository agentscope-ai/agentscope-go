# Behavior genome (Experimental)

The `genome` package reifies an agent's behavior determinants into a versioned,
content-addressed descriptor with fragment-level diff and a `Parent` lineage
link (DAG traversal arrives with the provenance store). It is
the substrate for the [self-evolving-agent RFC](https://github.com/agentscope-ai/agentscope-go/issues/306):
"git for agent behavior."

This first slice delivers **reification and diff only**. There is no evolution,
flow-type checking, promotion gate, or memory evolution here. The capability
skeleton is present as a typed structure that a later flow-type system will
check; slice 1 validates *well-formedness*, not flow-safety. The package is
Experimental (see [STABILITY.md](../STABILITY.md)).

## Concepts

- A **Genome** is configuration — what determines behavior. Runtime conversation
  state lives separately in `agent.AgentState` and is never genome content.
- A **Fragment** is one behavior determinant, identified by a stable `Key`
  (for example `system_prompt`, `model.primary`, `tool.bash`). Its `Kind`
  selects how a later Capture/Express interprets the opaque `Spec` JSON.
- A **CapabilityDesc** records a fragment's effects (`read_only`, `local_write`,
  `network`, `external_side_effect`, `privileged`) and resources. Slice 1 hashes
  it as content; flow labels arrive with item 2.
- A **DependencyManifest** names the external identities a genome depends on
  (models, tools, skills, middleware). It participates in the content address.

## Content addressing

`Seal` validates well-formedness, normalizes fragment and manifest order, and
computes the ID:

```go
g, err := genome.Seal(&genome.Genome{
    SchemaVersion: genome.SchemaVersion,
    Fragments: []genome.Fragment{
        {Key: "system_prompt", Kind: genome.KindPrompt, Spec: json.RawMessage(`{"text":"be helpful"}`)},
    },
})
// g.ID is SHA-256 of the canonical behavior content.
```

The ID addresses the **behavior content** — `SchemaVersion`, `Fragments`, and
`Manifest`. `Parent`, `Created`, and `Actor` are lineage and provenance metadata:
they are recorded on the genome but excluded from the address, so identical
effective behavior with identical dependency versions yields an identical ID
regardless of who captured it or when. This resolves the
[RFC](https://github.com/agentscope-ai/agentscope-go/issues/306) wording
"identical effective behavior ⇒ identical ID". Re-expressing an ancestor genome
(a rollback) keeps its ID; a derive that produces earlier content likewise
reproduces that content's existing ID rather than minting a new one.

`Parent`, `Created`, and `Actor` are **advisory** metadata on the genome object:
a derive that reverts to earlier content yields the ancestor's existing ID with
a different `Parent`, so one content ID can name several history points and a
store keyed by ID keeps only one copy. The content address names behavior, not a
unique history point.

Canonicalization uses sorted object keys, no insignificant whitespace, fragments
ordered by `Key`, and manifest entries sorted by their identity fields. Numbers
are preserved verbatim, so large integers do not lose precision through a
`float64` round trip. A change to fragment content, a capability, or a dependency
version changes the ID. Number *representation* is significant (`1` and `1.0`
hash differently), and capability `Effects`/`Resources` are hashed as ordered
slices in this slice; both are deliberate, documented tradeoffs.

`Seal` and `Validate` agree on input validity: a spec must be a single complete
JSON value (trailing data is rejected), and repeated object keys are rejected as
malformed so a shadowed key cannot silently change meaning. Unknown fragment
kinds and capability effects are rejected (catching typos), as are invalid UTF-8
and unpaired `\u` surrogates, so a spec cannot silently canonicalize to a
different meaning. A nil and an empty fragment list (or manifest list) normalize
to the same address.

`Validate` checks schema and structure; `VerifyID` additionally recomputes the
address and returns `ErrCorruptGenome` on tampering. Errors are `ErrSchema`
(unknown schema), `ErrMalformed` (empty/duplicate key, unknown kind/effect, invalid spec
JSON), and `ErrCorruptGenome`.

## Diff

`Diff(a, b)` compares fragments by `Key` and dependencies by the fragment they
back, returning add/remove/change operations ordered by `Key`. Fragment content
is compared canonically, so spec key order and whitespace do not create spurious
changes. `GenomeDiff.Changes` holds fragment changes; `GenomeDiff.Manifest` holds
dependency changes, so a manifest-only derive is no longer an empty diff.
`GenomeDiff.Hash` covers both, so two different manifest-only changes get
different hashes. `GenomeDiff.ChangedKeys()` returns every changed key — fragment
keys plus manifest pseudo-keys (`manifest.<type>.<key>`) — ready to pass to a
provenance entry. Lineage differences are reflected in the content ID, not the
diff.

Each dependency (`ModelDep`, `ToolDep`, `SkillDep`, `MiddlewareDep`) carries a
`Fragment` field naming the fragment it backs, so a manifest change is attributed
to that fragment (a primary and a fallback model from one provider stay
distinct). `Seal`, `Validate`, and `VerifyID` reject two dependencies of one type
that share the key `Diff` uses — so unnamed dependencies that would collide must
be named — and a `Fragment` that names no fragment in the genome (catching typos).
The `manifest.` prefix is reserved so a fragment key can never collide with a
manifest pseudo-key, and pseudo-keys are type-qualified (`manifest.<type>.<key>`)
so an unnamed skill and middleware both called `search` stay apart.

```go
d := genome.Diff(oldGenome, newGenome)
for _, c := range d.Changes {
    // c.Key, c.Op (genome.OpAdd | OpRemove | OpChange), c.Before, c.After
}
keys := d.ChangedKeys() // fragment keys + manifest.<type>.<key> pseudo-keys
```

## Deferred (later slices of #306)

- `Capture` from a declarative construction spec and its pure inverse `Project`.
- `Express` (reconstruct an agent) and `Rollback`, which need host registries and
  an agreed auto-tool reproduction mechanism.
- A dedicated append-only `ProvenanceStore` (capture/derive/express/rollback/diff
  events, lineage walk, blame).
- The information-flow type system (item 2), sealed arena + `ProofOfImprovement`
  (item 3), safe-point `Reconfigure` + `PromotionGate` (item 4), and memory
  evolution (item 5).

See the [RFC](https://github.com/agentscope-ai/agentscope-go/issues/306) and the
slice-1 design contract posted there for the full contract and open questions.
