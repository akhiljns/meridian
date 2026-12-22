# Meridian: design

Meridian is a domain-agnostic decision graph library for Go. You describe options as a weighted graph, give it facts about the current situation, and it returns a decision tree: what can be done now, what each choice opens up, and which paths matter most. It knows nothing about credit, finance or any other domain. Credit is only an example in `examples/credit`.

Licence: Apache-2.0. Module: `github.com/akhiljns/meridian`. Remote: `git@github.com:akhiljns/meridian.git`.

## Goals and non-goals

Goals
- A general graph that takes weights (constants, expressions over facts, or an external overlay).
- Free-flowing decisions: several entry points, branching, any order, no single root.
- Deterministic: same facts, graph version and weight set give the same result.
- Explainable: every result carries a trace of what fired and why.
- Versioned: a graph version is immutable and identified by a content digest.
- **Storage-agnostic**: any backend (plain Postgres, Postgres with AGE, Neptune, files, memory) can be plugged in, mixed, and proven correct by one conformance suite.

Non-goals
- No domain vocabulary in the core.
- No network or database call on the evaluation path.
- The library stores no facts. It stores graph definitions, weight sets, embeddings and decision records (ids, a one-way inputs hash and the trace).
- The library calls no embedding or LLM provider. It defines interfaces only.

## Model

| Concept | Meaning |
| --- | --- |
| Facts | Typed map supplied by the caller for one evaluation. |
| Node | A decision or action: `id`, `kind`, `tags`, opaque `payload`, `entry`, `applies_when`, named `weights`, optional `effects`. |
| Edge | `from`, `to`, `type`, optional `when`, optional `weight`. |
| Scorer | Combines a node's weight dimensions into one number (for example `impact / effort`). |
| WeightSet | Overlay of weight overrides keyed by node id and dimension. Same graph digest, own digest, recorded in every result. |
| Policy | Consumer guardrails that run after the engine, in code, outside the graph. (Hook not built yet.) |

Expressions are CEL (`cel.dev/cel-go`): typed, non-Turing-complete, deterministic, and type-checked when the graph loads.

### Edge types (all evaluated per path)

| Type | Meaning |
| --- | --- |
| `next` | Taking `from` opens `to`. Optional `when`; `weight` multiplies the target's contribution (0 means 1). |
| `requires` | `to` is blocked on a path until `from` is on that path. A false `when` waives it. A node with an unmet requirement is never a root. |
| `excludes` | `from` and `to` cannot share a path (symmetric). Whichever comes first wins, so alternatives appear as separate branches. |
| `boosts` | With `from` on the path, `to`'s score is multiplied by `weight` (required, above 0; below 1 is a penalty). |

### Effects

A node may declare `effects`: fact name to a CEL expression, predicting how the facts change if the node is taken. All expressions read the pre-state and are applied together. Later nodes, edge conditions and requirements on that path see the changed facts, which is how "apply for a card" can become possible after "clear overdue". Only int, double, bool and string facts can change. The caller's facts are never modified, and each path has its own state.

### Path scores

Each step contributes `depth_discount^depth * edge_weight * node_score`. `settings.aggregate` combines contributions: `sum` (default), `max` or `mean`.

## Evaluation

1. Compile once into an immutable snapshot. Every expression is checked here.
2. Score every node against the initial facts (for the trace).
3. Roots: nodes that are `entry` or have no incoming `next`, and that pass admission.
4. Expand each root depth-first along `next` edges up to `max_depth`. A node joins a path only if it applies, its requirements hold, nothing on the path excludes it, and it still scores at least `min_score` after boosts. A node appears at most once per path. After expanding the children, keep the best `beam_width` subtrees.
5. Sort roots and siblings by best path score, breaking ties by id. Mark every retained node as reached and count the leaves. Return the forest, ranked paths, the "next" list and the trace.

When `max_paths` is at most a quarter of the leaf count, path collection keeps only that many candidates. Once full, a heap exposes the lowest retained score. Each subtree's `Best` bounds every leaf below it, even when an intermediate step scores higher than its descendants. Path collection skips a subtree and its remaining siblings only when that bound falls strictly below the cutoff. Equal scores still compete by slash-joined path ids, with traversal order breaking identical keys. With a higher limit, or if any path score is NaN, it sorts every leaf and truncates the list.

A failing expression (for example a missing fact) drops that node, edge or effect and is recorded in the trace; a wrongly typed fact fails the evaluation. Node outcomes in the trace describe the initial facts; with effects, a node can still be reached later in a path.

## Backends: capability interfaces

Evaluation runs on an in-memory snapshot, so a backend never affects results. A backend only decides where things live and how analysis and search run. Capabilities are separate small interfaces; implement the ones you can, and combine backends freely.

| Capability | Interface | Required | Reference implementation |
| --- | --- | --- | --- |
| Graph versions | `store.Store` | yes | `store/memory`, `store/file` |
| Version listing | `store.Lister` | no | memory, file |
| Weight sets | `store.WeightSetStore` | no | memory |
| Decision records | `store.DecisionLog` | no | memory |
| Graph analysis | `analysis.Analyzer` | no | `analysis.Reference(store)` works over any store |
| Vector search | `embed.Index` | no | `embed/memory` |

- **Analysis** (downstream, upstream, cycle nodes, unreachable nodes, version diff) is an authoring and review tool. A backend with a native query language implements it natively; any other backend gets identical answers from `analysis.Reference`.
- **Vector search** is its own interface so it can sit in a different system from the graph, for example graph versions in Neptune and vectors in Postgres with pgvector.
- **Conformance:** `storetest` holds the suite per capability. Expected values are worked out by hand on fixture graphs, and the Postgres analysis is also compared against the reference on randomised graphs. A new backend (AGE, Neptune, DynamoDB) is done when it passes the suite.

Planned backend modules, each separate so the core stays dependency-free: `pgstore` (built), `agestore` (Cypher via AGE, for clusters that have it), `neptunestore` (Gremlin or openCypher; vectors paired with pgvector or Neptune Analytics).

### pgstore (Postgres on RDS, no graph extension)

Separate module `github.com/akhiljns/meridian/pgstore`, pgx v5. Implements all capabilities.

| Table | Purpose |
| --- | --- |
| `graphs`, `graph_versions` | Name and immutable versions; `document` is the canonical JSON as hashed (`json`, not `jsonb`, so text and digest never drift). |
| `nodes`, `edges` | Projection of the document for queries. Evaluation never reads them. |
| `weight_sets` | Immutable weight sets. |
| `decisions` | Graph, version, digest, weight set digest, inputs hash, next ids, trace. No facts. |
| `node_embeddings` | `vector(n)` column with an HNSW cosine index. Optional: only created when `WithEmbeddings(n)` is set. One vector length per installation; the `model` column separates models of the same length. |
| `schema_migrations` | Applied migration numbers. |

- `Migrate` is idempotent and serialised with an advisory lock, so several processes can call it at startup. Embeddings can be enabled later on an existing schema.
- Analysis uses recursive CTEs. Traversals use `(node, depth)` rows under `UNION`, which bounds the set at nodes² and terminates on cycles. All ordering uses `COLLATE "C"` to match Go's byte order whatever the database collation.
- pgvector is sent as text with an explicit cast, so no per-connection type registration is needed. On RDS, `CREATE EXTENSION vector` needs `rds_superuser`, or run it once as an admin.
- Search with a filter on version and model is exact per query plan; the HNSW index helps unfiltered nearest-neighbour use.

## Layout

```
meridian/                         core module (no database dependency)
├── graph/        document model, validation, canonical form, digest, WeightSet
├── expr/         CEL wrapper
├── engine/       Compile, WithWeightSet, Evaluate, DecisionOf, InputsHash
├── trace/
├── store/        capability interfaces; store/memory; store/file
├── analysis/     Analyzer interface, in-memory Reference
├── embed/        Embedder and Index interfaces; embed/memory
├── storetest/    conformance suites for every capability
├── meridiantest/ golden-case runner
├── cmd/meridian/ validate, digest, test, eval
├── examples/credit/
└── pgstore/      separate module
```

## Status

- Phase 1 (core evaluator, file store, CLI, golden cases): done.
- Phase 2 (requires, excludes, boosts, effects, aggregates, WeightSets): done.
- Phase 3 (backend abstraction, conformance suite, `pgstore` with recursive-CTE analysis and pgvector): done and run against PostgreSQL 16 with pgvector.
- Next: CLI for diff, release check and weight sets; policy hook; `agestore` and `neptunestore` modules; model re-ranking in shadow mode.

## Decisions

- `max_depth` counts next-steps from a root (default 4). An edge `weight` of 0 means 1.
- Int/double comparison is allowed in CEL (`overdue_amount > 0`); arithmetic is strict (`x * 2.0` for a double `x`).
- `examples/credit` is data plus a test inside the core module, not a separate module.
- The `inputs_hash` is a hash of the facts the graph reads. Low-entropy facts can be brute-forced, so treat it as pseudonymous.
- Graphs with the same content under two version labels are allowed; a digest lookup returns the earliest.
