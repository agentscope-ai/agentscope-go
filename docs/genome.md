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
malformed so a shadowed key cannot silently change meaning. Invalid UTF-8 and
unpaired `\u` surrogates are rejected too, so a spec cannot silently canonicalize
to a different meaning. A nil and an empty fragment list (or manifest list)
normalize to the same address.

`Validate` checks schema and structure; `VerifyID` additionally recomputes the
address and returns `ErrCorruptGenome` on tampering. Errors are `ErrSchema`
(unknown schema), `ErrMalformed` (empty/duplicate key, unknown kind, invalid spec
JSON), and `ErrCorruptGenome`.

## Diff

`Diff(a, b)` compares fragments by `Key` and dependencies by the fragment they
back, returning add/remove/change operations ordered by `Key`. Fragment content
is compared canonically, so spec key order and whitespace do not create spurious
changes. `GenomeDiff.Changes` holds fragment changes; `GenomeDiff.Manifest` holds
dependency changes, so a manifest-only derive is no longer an empty diff.
`GenomeDiff.Hash` covers both, so two different manifest-only changes get
different hashes. `GenomeDiff.ChangedKeys()` returns every changed key — fragment
keys plus manifest pseudo-keys (`manifest.<fragment>`) — ready to pass to a
provenance entry. Lineage differences are reflected in the content ID, not the
diff.

Each dependency (`ModelDep`, `ToolDep`, `SkillDep`, `MiddlewareDep`) carries a
`Fragment` field naming the fragment it backs, so a manifest change is attributed
to that fragment (a primary and a fallback model from one provider stay
distinct). `Seal` rejects two dependencies of one type naming the same fragment,
and reserves the `manifest.` prefix so a fragment key can never collide with a
manifest pseudo-key.

```go
d := genome.Diff(oldGenome, newGenome)
for _, c := range d.Changes {
    // c.Key, c.Op (genome.OpAdd | OpRemove | OpChange), c.Before, c.After
}
keys := d.ChangedKeys() // fragment keys + manifest.<fragment> pseudo-keys
```

## Provenance

A dedicated append-only `ProvenanceStore` records genome lifecycle events
(`capture`, `derive`, `express`, `rollback`, `diff`) over the lineage. It is
independent of `thread.Store`: that log's fixed entry kinds and owner-epoch
machinery do not fit a single-owner genome lineage. Memory and file
implementations are provided (`NewMemoryProvenanceStore`,
`OpenFileProvenanceStore`); the file store is JSON Lines, replays on open, and
recovers a torn final line.

`Append` records one event atomically and returns its seq; a non-empty
`DedupKey` already present is an idempotent retry **only for the same event** —
reusing a key for a different event returns `ErrProvenanceConflict` rather than
silently dropping it. `ChangedKeys` is accepted only on `derive`/`rollback`
entries, and `derive`/`rollback` require a `ParentSeq`; persisted strings
(`GenomeID`, `Parent`, `Actor`, `DiffHash`, `DedupKey`, `ChangedKeys`) must be
valid UTF-8 so they round-trip through JSON unchanged; when both `Parent` and
`ParentSeq` are set they must agree (`Parent` is the `GenomeID` of the `ParentSeq`
entry). `Read`/`Get`/`Head` return detached copies. Each entry carries a
genome-owned `EnvEpoch` (a model/provider fingerprint), a schema version `v`,
and an optional `Sig` (stored, not verified in this slice).

The file store is **single-writer**. `Open` takes a non-blocking exclusive lock
on a separate lock file named by the log's file identity (device + inode on Unix,
volume + file index on Windows) in a shared directory, held until `Close`; a
second writer gets `ErrProvenanceLocked`. Hard links and symlinks to the same
file share that identity even across directories, so an alias cannot acquire a
second writer lock. The lock is on a separate file so replacing the log does
not transfer it, and the OS releases it if the process dies. Because opening the
log truncates a torn final line (itself a write), a reader that opened the log
mid-append could otherwise cut an in-progress entry; the lock prevents that.
`OpenFileProvenanceStoreReadOnly` opens **without** the lock and **without**
truncating, so a tool can run `Lineage`/`Blame` while a writer holds the log; it
skips a torn final line and `Append` on it returns `ErrProvenanceReadOnly`. The
lock is advisory, so as defense-in-depth `Append` also returns `ErrProvenanceStale`
when the file size differs from this handle's offset, the file cannot be stated,
or `os.SameFile` shows the path was replaced by a different file. After a failed
`Sync` the entry may still be durable, so a retry after restart must use a
`DedupKey`. A torn final line is truncated on open with a logged warning (an entry
may have been lost). A log line whose schema `v` is unknown, whose `parent_seq` is not
below its `seq`, or whose parseable bytes (newline-terminated or a
complete-but-unterminated final record) are invalid UTF-8 or carry an unpaired
surrogate, is refused on replay (`ErrProvenanceCorrupt`) rather than silently
rewritten to U+FFFD; only an unparseable final line is recovered as a torn tail.

`Lineage(ctx, store, seq)` returns the exact history chain from the entry at
`seq` back toward the root, following `ParentSeq`. `Blame(ctx, store, seq, key)`
returns the most recent entry in that chain whose `ChangedKeys` contains the key,
so it answers for the revision the agent is running, not a sibling branch. Both
return `ErrProvenanceNotFound` for an unknown start seq rather than an empty
result. `ChangedKeys` is what makes fragment attribution possible — a `DiffHash`
alone cannot name a single fragment; `GenomeDiff.ChangedKeys()` (see Diff) also
covers manifest changes.

**Entry-level parent link.** A content ID is a behavior address that several
history points can share (a revert reproduces an ancestor ID), so it cannot name
a unique history node. Each entry therefore carries `ParentSeq`, the seq of the
parent entry it derives from (0 for a root); `Parent` (the parent's content ID)
stays as an advisory behavior reference. A parent must be recorded before its
child, so `ParentSeq` strictly decreases along the chain and the walk cannot
cycle. This keeps a revert's full chain and scopes `Blame` to one revision. A
revision ID that hashes its parent (git-commit-style) is the federation-ready
evolution (item 3); `ParentSeq` is exact within one store.

`ParentSeq` names the revision an event leaves. For `derive` it is the parent
derived from. For `rollback` it is the revision being left, and `ChangedKeys` and
`DiffHash` are relative to that `ParentSeq` entry; the rollback target is named by
`GenomeID`, which can match several entries, so a caller may also need the target's
seq (the `Rollback` slice depends on this). `express` and `diff` record an
operation against a revision and carry no `ChangedKeys`.

```go
parentSeq, _ := store.Append(ctx, &genome.ProvenanceEntry{
    Kind: genome.EntryCapture, GenomeID: parent.ID, Actor: "evolver",
})
childSeq, _ := store.Append(ctx, &genome.ProvenanceEntry{
    Kind: genome.EntryDerive, GenomeID: child.ID, Parent: parent.ID, ParentSeq: parentSeq,
    DiffHash: h, ChangedKeys: []string{"system_prompt"}, Actor: "evolver",
})
chain, _ := genome.Lineage(ctx, store, childSeq)
entry, ok, _ := genome.Blame(ctx, store, childSeq, "system_prompt")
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
