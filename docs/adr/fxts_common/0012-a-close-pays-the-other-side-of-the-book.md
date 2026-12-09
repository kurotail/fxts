# 12. A close pays the other side of the book, and `wire` owns that rule

Status: accepted. Extends [ADR-0004](0004-wire-owns-the-message-contract.md): the
package that spells the contract also owns which side of the book a place and a close
transact against.

## Context

A bid and an ask are two prices for one symbol, and which one a transaction
transacts against is not a matter of taste: a market buy pays the ask, a market sell
sells into the bid. Opening a position follows that — `wire.PlaceOrderPayload.OpenPrice`
prices a BUY at the ask and a SELL at the bid, and every service reads it from there.

Closing did not have one owner. Three places had written the rule out themselves:

- `fxts_risk`'s exported `ClosePrice`, used to build Equity and therefore Margin Level.
- `fxts_trading`'s `closePrice` in `internal/repo/batch.go`, used for the `closes` row and
  the `balance_change` it credits.
- `frontend/demo.ts`, the offline rehearsal of trading's numbers.

All three said the same thing, and the thing they said was the side the position
*opened* at: a long was priced at the ask, a short at the bid. That was written down as a
deliberate correction to the Proposal, in `docs/fxts_trading/ARCHITECTURE.md`'s
divergence table — "the spec priced a long's exit at the bid, which is where a *short* is
exited; a long closes where a long can actually close".

That justification is backwards, and issue #4 showed what it costs. A long is a position
you leave by selling. It has no order that transacts against the ask, so pricing it there
is pricing it at a price it cannot trade at. In the replay the issue reports — balance
13000, a long of 1000 units of KRMUSD opened at 100 with margin 10000 — the quote at
15:00.0 is bid 92.000 / ask 92.300. The bid puts Equity at 5000 over Used Margin of 10000,
which is a Margin Level of exactly the 0.5 stop-out level the engine acts at. The same
quote read at the ask says Equity 5300 and Level 0.53, which is the 53.00% the report
records as untriggered, so nothing is breached and the liquidation waits for a later
batch — about five seconds in the replay, until that gap between the two prices closed.
The issue's point is that gap is a spread: risk received and evaluated `Bid=92.000` about
3 ms after it was published, so the difference between the two rows is not broker latency.

The second consequence is quieter and worse. Pricing both ends of a round trip at the same
side makes the spread cost nothing: open a long at the ask 100.030, close it at 100.030,
and the account has turned a position over for zero. A long's Equity on an unchanged
market reads as if unwinding it were free, and an account with an unbroken feed shows a
Level it would only reach after paying the spread.

## Decision

- **`wire.ClosePrice(side string, q Quote) Money` is the rule**: the bid for a long, the
  ask for a short. It takes the side the order *opened* with, because a close carries no
  side of its own and the order row is the only source of one. It is the mirror of
  `OpenPrice`, and the mirroring is the point.
- **The two services import it and their copies are deleted.** `fxts_risk` calls it
  directly and unscaled — it prices Equity and writes no price anywhere. `fxts_trading`
  applies `wire.Scale10` on top of it and refuses a price that rounds to
  non-positive (`VALIDATION`), because `closes.close_quote` is `numeric(38,10)` and an
  11th decimal would credit PnL computed from a price the ledger cannot store. That
  rounding and that refusal are trading's business; which side to pick is not.
- **`wire`'s boundary grows by one sentence and no more** (`wire/doc.go`): this package
  knows which side of the book a place and a close transact against. The stop-out level,
  the decision to close, and when to act on it stay above it, in `fxts_risk`.
- **The divergence row is deleted, not rewritten.** The built rule is the Proposal's rule
  again, so it is no longer a divergence, and a table of departures from the spec that
  contains a row where we match the spec is a table that lies about the next reader's
  search.
- **The frontend demo flips with the backend.** Its whole purpose is to rehearse the
  numbers trading will produce, so a simulator that pays the spread one way while
  trading pays it the other is a rehearsal that teaches the wrong arithmetic
  (`frontend/demo.ts`, `frontend/gateway.test.ts`).
- **Historical `closes` rows are left alone.** Each one records a price a transaction was
  actually processed at and the `balance_change` that was credited from it; rewriting them
  would restate a ledger to match a rule that changed afterwards. A restatement of
  past closes, if it is ever wanted, is an operator decision with its own ADR — this one
  decides what a close is priced at from now on.

## Consequences

- A position now costs the spread on the way out, so a market that has not moved is not a
  flat position: a newly opened long shows an unrealized loss of `spread × amount` at
  once. Every number in `docs/fxts_risk/ARCHITECTURE.md`'s money block means that.
- Equity, and therefore Margin Level, moves on the side a position can exit at. A long is
  stopped out on the bid, which is earlier than the ask was; that is the fix issue #4 asks
  for, and it is the direction that matters — a liquidation that arrives early is a
  liquidation at a worse price, one that arrives late is a liquidation that never arrived.
- Trading credits `spread × amount` less per round trip than it did, so an account that
  opened and closed on an unchanged market now ends with less balance than it started
  with. `margin_returned` is unaffected: it comes from the margin stored at open, and the
  `quota = balance − Σ(open margins)` invariant holds either way.
- `gateway_closes` shows the new `close_quote` for closes written after this change and
  the old one for rows written before it. The gateway computes no price, so nothing
  translates between them.
- Risk's boundary tests are re-derived rather than shifted: the boundary number now sits
  on the **bid** with an ask one tick above it, so the exact `Level == 0.5` case is still
  exact and still the case that proves the inclusive comparison.
- The rule is pinned where each consequence is felt rather than in one place: `wire` for
  the side, `fxts_risk/internal/risk` for the level it produces, `fxts_trading/internal/repo`
  for the money it credits, and the frontend tests for the numbers a caller rehearses.
- `fxts_common` gains an exported function, which is a backward-compatible change to a
  published module: tagged `backend/fxts_common/v0.1.4`, and the three services bump their
  pin in a separate commit (`docs/adr/fxts_common/0001` is what makes that ordering safe —
  a tag is a record of what the module was at that commit, not of what consumes it).
