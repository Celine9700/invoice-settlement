# Tokenized invoice settlement

Sells one fictional invoice for test cash and keeps both parties' balances explainable when the service dies in the middle. Solidity contracts swap the two assets atomically. A Go service collects consents, submits one transaction per instruction, posts a four-line journal once the ledger accepts it, and compares the journal with the chain.

Everything is synthetic and local: fictional parties, public test keys, a simulated chain in one process. "Accepted" is a signal from the test fixture and says nothing about finality on a real network.

## Run

Needs Go (1.22 or newer fetches the 1.25 toolchain), PostgreSQL 16 through `PG_BIN` or `PATH`, and Node only to recompile contracts.

```
make setup         # npm ci --ignore-scripts, compile contracts with solc 0.8.36
make test          # all suites; also checks that artifacts match the sources
make demo          # SET-042: exchange, SIGKILL after broadcast, restart, reconcile
make bench-smoke   # 20 invoices
make bench         # 100 and 1,000 invoices with 1 and 10 clients
make report        # regenerate reports/rule-matrix.md
```

Every run creates its own PostgreSQL cluster, database and chain under `/tmp` and removes them. There is no shared test data to reset. A failing random sequence appends its seed to `results/failing-seeds.txt`; replay it with `SEED=n go test -run TestP3_05_Invariants ./contracts/test`.

## How it works

```
requester, buyer, seller, approver
      | bearer token (loopback HTTP)
  service process: API ---- PostgreSQL: instructions, decisions, outbox,
      |                      attempts, blocks, events, journal
      +-- worker: read blocks, apply acceptance, post, recheck, dispatch
             | JSON-RPC
  devchain process: Settlement -> TestCash, InvoiceToken -> Policy
```

1. A draft and its blocked outbox row are one transaction. The API shows the exact units and the missing approvals.
2. Buyer, seller and approver each send the hash of the terms they read. The service's simulated signer signs that hash (EIP-712).
3. Approval releases the outbox. The worker stores the signed transaction, then broadcasts it. A retry sends the same bytes, so it has the same hash and nonce and can execute only once.
4. The contract checks role, consent, deadline, owner, cash, eligibility and unused id, then moves both assets or neither.
5. The worker follows the canonical chain. Replaced blocks stay stored as superseded and send the instruction back to `checking`.
6. Only events in accepted blocks are posted. The database rejects a journal that does not have four lines, does not net to zero per asset, or has no accepted block, and it refuses edits.

States: `draft, authorized, submitted, included, settled`, plus `checking`, `failed` (with a reason) and `cancelled`. Contradictory evidence or a change to accepted history opens a row in `exceptions` and stops the worker, also across restarts, until someone sets `resolved_at`.

| Path | Content |
|---|---|
| `contracts/src`, `artifacts` | Solidity sources; committed ABI and bytecode |
| `contracts/test` | contract tests, random sequences, rule fixtures |
| `chain` | signed terms, the ledger interface, JSON-RPC and scripted adapters |
| `service`, `db` | API, worker, journal, reconciliation, rebuild; schema |
| `reference` | independent model, standard library only |
| `fixtures` | actors, ten scenarios with hand totals, ten incident rules |
| `devchain`, `harness`, `cmd` | local chain, process control, programs |

### Who may do what

| Actor | May | May not |
|---|---|---|
| R requester | draft, cancel | consent, approve |
| B, C buyer and S seller | consent or reject own deals, cancel | draft, approve |
| O approver | approve or reject, cancel, see all reports | draft, consent |
| Q requester and approver | approve other people's requests | approve its own |
| D dispatcher | submit signed terms | change terms; it has no API login |
| A admin and issuer | issue assets, set eligibility and roles | settle |

Holders cannot transfer tokens directly; only the settlement contract moves them. A holder can redeem their own assets.

## Why a chain, and when not

| | This design | One PostgreSQL database |
|---|---|---|
| Who can change records | each move needs three signatures and passes the contract | whoever administers the database |
| Who can verify | every institution with a node | whoever the operator gives access |
| Private data | addresses, amounts, invoice numbers and times are visible to all ledger readers | stays with the operator |
| Failure handling | unknown submissions, replaced blocks, recovery | one transaction, nothing in flight |
| Cost | node, keys, contract upgrades, reconciliation | one database |

Choose the database if all parties accept one operator. `cmd/lab/sqlonly.go` is that variant, used as the benchmark baseline. Choose the ledger only if separate institutions must verify ownership without trusting each other's records.

Trust boundary: in this fixture the service holds every party's signing key, so a compromised service could forge all three signatures. In production each party's custody provider would sign the terms hash itself, and the service would receive only signatures. The contract would not change.

## Decisions and deviations from the spec

- **Go instead of TypeScript, Go tests instead of Foundry.** The owner chose the languages, and Foundry is not installed.
- **Signatures instead of approval transactions.** The spec has each account approve on the contract. Here they sign, and one transaction carries all three signatures. This leaves one submission to recover instead of four. The cost: consents emit no event of their own. `Settled` names the approver.
- **The clock is the block time.** The API and the contract then use the same source for expiry. The fixture starts at 2030-01-01 11:00:00 UTC and each block adds a second.
- **Fork pinned to Osaka.** geth's development default enables unfinished forks.
- **Rejecting is cancelling.** Both are recorded in the database and on the contract.
- **Issuing or redeeming after opening** is not journaled, so it shows as a difference in the report. It needs its own journal type before real use.
- **Rebuild writes to a new database.** The journal is append-only, so the original is compared with, never edited.

## Acceptance

| Task | Tests | Result |
|---|---|---|
| P3-01 | `TestP3_01_ScenarioTotals`, `_ActorsAreDistinct`, `_ReferenceIsIndependent` | partial: tests pass; review by a second person open |
| P3-02 | `TestP3_02_*` (6) | pass |
| P3-03 | `TestP3_03_*` (5), `FuzzP3_03_CentsMatchReference` (seed inputs only in `make test`) | pass |
| P3-04 | `TestP3_04_KillAfterBroadcast`, `_KillBeforeJournalCommit`, `_KillBeforeBroadcast`, `_AcceptedHistoryChangeStopsTheWorker`, `_ConflictingEvidenceNeedsReview`, `_DatabaseEnforcesTheJournal` | pass |
| P3-05 | `TestP3_05_Invariants` (3 fixed seeds and 1 random, 250 steps each), `_InvariantCheckerNoticesOneCent`, `_RuleMatrix` | pass; see [the matrix](reports/rule-matrix.md) |
| P3-06 | `TestP3_06_S01` to `S10`, one per scenario | pass |

The scenarios run real service and chain processes, and the crash tests use SIGKILL. The duplicate-event half of S02, the conflicting-evidence tests and rule R09 use the scripted adapter, because a correct contract cannot emit such evidence.

P3-07 to P3-09 are extensions and were not started.

## Measurements

`make bench` on an otherwise idle i7-1370P under WSL2, one run per row, local simulated chain with 50 ms blocks. No duplicates, unmatched balances or errors in any run. Raw data: `results/bench-20261229T075452Z.json`.

| Variant | Invoices | Clients | Seconds | API p50 ms | API p95 ms | Acceptance to posting p95 ms | Recovery s |
|---|---:|---:|---:|---:|---:|---:|---:|
| ledger | 100 | 1 | 3.11 | 7.1 | 10.7 | 89 | 0.24 |
| sql-only | 100 | 1 | 1.06 | 2.5 | 5.1 | n/a | n/a |
| ledger | 100 | 10 | 2.16 | 17.6 | 25.4 | 599 | 0.20 |
| sql-only | 100 | 10 | 0.43 | 2.4 | 52.3 | n/a | n/a |
| ledger | 1,000 | 1 | 35.7 | 8.1 | 14.1 | 142 | 0.39 |
| sql-only | 1,000 | 1 | 14.7 | 2.8 | 10.7 | n/a | n/a |
| ledger | 1,000 | 10 | 26.9 | 25.5 | 54.0 | 987 | 0.42 |
| sql-only | 1,000 | 10 | 3.9 | 2.2 | 51.3 | n/a | n/a |

At 1,000 invoices and 10 clients the ledger variant took about 7 times as long as the SQL-only one.

API times cover the four POST requests per invoice. Recovery is the time from starting the killed service again until 20 interrupted settlements are posted. The SQL-only variant has no acceptance step and nothing in flight, so those columns do not apply. It also skips authentication and signing.

**Release decision.** Fit to show as a local demonstration. Not fit for real assets: see the limits below, and nobody outside the build has reviewed it.

## Limits

- One relayer with fixed gas fees. A public network needs fee estimates and same-nonce replacement.
- An instruction the contract would refuse at the current head fails for good, even if the cause sits in a block that is later replaced. A new instruction is then needed.
- One worker, serial postings. An advisory lock keeps a second process idle.
- No rate limit, no TLS, static test tokens. The service refuses to listen beyond loopback.
- Resolving an exception is a manual SQL update.
- The reason for an on-chain revert is found by replaying the call at the end of its block, so another transaction in that block could change it.
- Reconciliation asks about known holders. An unknown holder would appear as a shortfall at a known one, not by name.
- The service trusts its RPC endpoint. A node that lies consistently about blocks and balances would not be noticed.
- No CI configuration.

## License

The original code and documentation are licensed under the [MIT License](LICENSE).
The compiled contracts include OpenZeppelin code. See the [third-party notices](THIRD_PARTY_NOTICES.md) for its MIT license and copyright notice.
