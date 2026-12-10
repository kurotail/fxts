# Flows

Two commands followed end to end, in time order: a user's place and close, and a
liquidation. Each service's `docs/<service>/ARCHITECTURE.md` draws that service's own
shape; these two diagrams exist because both commands cross all four modules, and the
interesting part is what each module does *while the other is still working*.

Paths follow `GLOSSARY.md`: a path that crosses services is written from the repository
root, an ADR is named by number. The message shapes are in
`docs/fxts_common/MESSAGES.md`, not restated here.

## A user places an order and closes it

```mermaid
sequenceDiagram
    autonumber
    actor Caller
    participant GW as fxts_gateway cmd/server
    participant GDB as Postgres fxts_gateway
    participant OB as broker fx.orders
    participant TR as fxts_trading orders engine
    participant PG as Postgres fxts_trading
    participant TS as gateway trade stream

    Caller->>GW: POST /orders with an access token
    GW->>GW: scope, rate limit and field rules, decided at the edge
    GW->>GDB: read the account binding, its status and the caller's role
    GW->>PG: for a close, read gateway_orders to match order_id to that account
    GW->>GW: mint order_id for a place or close_id for a close, fresh command_id
    GW->>OB: Publish one envelope, keyed account_id, every in-sync replica acks
    alt publish failed
        GW-->>Caller: 503 order_publish_failed, the command exists nowhere
    else publish acked
        GW-->>Caller: 202 with order_id and status pending
    end
    OB->>TR: Job on the partitions this instance holds, at-least-once
    TR->>TR: queue, then flush at BATCH_MAX_MSGS or BATCH_MAX_AGE
    TR->>TR: parse the envelope, age it, read the quote cache
    TR->>PG: one transaction for places, then closes, then account commands
    Note over TR,PG: locks in a fixed order, every guard evaluated in SQL after the lock is held, ADR-0002 and ADR-0010
    alt accepted
        PG->>PG: guarded UPDATE accounts, then a COPY of the accepted rows
        PG-->>TR: COMMIT
        TR->>PG: a second statement stamps commit_at, after the commit, ADR-0018
        TR->>OB: fx.trades OK, keyed account_id, header command_id
    else a guard refuses
        PG-->>TR: COMMIT, a refusal is an answer inside a transaction that committed
        TR->>OB: fx.trades REJECTED with error_code
    else the transaction never commits
        PG-->>TR: infrastructure error
        TR->>TR: retry to RETRIES, then drain one item at a time
        TR->>OB: fx.trades FAILED with error_code INTERNAL
    end
    alt the fx.trades publish fails
        TR->>TR: log it, count produce_failures_total, drop the events, ADR-0008
    end
    TR->>OB: Job.Commit, after the commit and after the publish, ADR-0001
    OB->>TS: every gateway instance receives every fx.trades message, ADR-0007
    TS->>TS: decode through wire, keep order commands of the accounts bound to each connected user
    TS-->>Caller: trade_event frame, status ok or rejected or failed
    TS->>OB: Commit once the batch has been fanned out, ADR-0015
    Caller->>GW: GET /orders is the same rows through the views, and is the record
    GW-->>Caller: the order with its close, when trading wrote one
```

What this is asserting, step by step:

- **`202 pending` answers the publish, not the command.** The gateway read nothing
  back in that response (`docs/adr/fxts_gateway/0003`), which is why the answer arrives on
  a socket or in `GET /orders` rather than in the body.
- **The gateway mints the ids because trading dedupes on them**
  (`internal/service/orders.go` writes `order_id` for a place and `close_id` for a close,
  each a fresh UUIDv7; `command_id` is fresh per publish attempt and never leaves the
  process). Ownership is the gateway's own binding table; trading sees no `user_id` it
  trusts (`docs/adr/fxts_trading/0009`).
- **Trading decides, in Postgres, after the lock.** The in-memory quote cache is a
  precheck, never the decision (`docs/adr/fxts_trading/0005`). A place moves `quota` by
  `price × amount / 10` and leaves `balance` alone; a close moves `balance` by the realized
  PnL and `quota` by that PnL plus the margin that comes back
  (`docs/fxts_trading/ARCHITECTURE.md`).
- **Three outcomes, one publish each.** `OK` means the row is durable, `REJECTED` means
  the caller or the market was wrong, `FAILED` means this service's infrastructure refused
  it after its retry budget. All three are acknowledged, so `FAILED` is a real answer:
  retry the same `order_id` or `close_id` with a fresh `command_id`
  (`docs/fxts_common/MESSAGES.md`).
- **A lost event is not a lost command.** The publish is attempted once; on failure the
  events are dropped and counted, and the outcome is still readable from `orders` and
  `closes` (`docs/adr/fxts_trading/0008`). The stream is live-only and stores nothing
  (`docs/adr/fxts_gateway/0008`), so `GET /orders` is where a caller that was disconnected
  looks.

## The risk engine force-closes a position

```mermaid
sequenceDiagram
    autonumber
    participant MK as cmd/loadgen fx.quotes
    participant RX as fxts_risk decision loop
    participant OB as broker fx.orders and fx.trades
    participant TR as fxts_trading orders engine
    participant PG as Postgres fxts_trading primary
    participant TS as gateway trade stream

    MK->>RX: quote batch, on this instance's own broadcast group
    RX->>RX: price every open position at the side it exits at, Equity and Margin Level
    Note over RX: one goroutine owns the view, so no decision is made against a half-applied batch, ADR-0001
    RX->>RX: a Level at or below STOPOUT_LEVEL claims every open position of that account, in one burst
    RX->>OB: FORCE_CLOSE per order, close_id reused, fresh command_id, source RISK_ENGINE
    Note over RX: a failed publish leaves the job unacknowledged and the close_id is retried
    OB->>TR: Job on fx.orders, at-least-once
    TR->>TR: source RISK_ENGINE is the only thing that makes a FORCE_CLOSE valid
    TR->>PG: close transaction, order row under FOR UPDATE, quote read inside it
    alt the order is still open and the quote is trusted
        PG->>PG: order CLOSED, balance by the realized PnL, quota by PnL plus released margin
        PG-->>TR: COMMIT
        TR->>OB: fx.trades OK with close_id, balance_change and margin_returned
    else trading refuses
        TR->>OB: fx.trades REJECTED, retriable or permanent
    end
    TR->>OB: Job.Commit, after the commit and the publish
    OB->>RX: a trade success names an account to refresh, not a balance to apply
    RX->>PG: scoped read of gateway_accounts and gateway_orders, on the primary only
    RX->>RX: install that state, evaluate it against current prices, release the hold
    RX->>OB: Commit only after the read and any required close publish succeeded
    OB->>TS: the same frame reaches the user, since force_close is streamed like any order command
```

What this is asserting:

- **The engine asks for everything at once and trades decides each one.** One position
  closing changes the account's Equity and Used Margin, and the rest are still under water
  by the same arithmetic; an ordering of closes would be a guess
  (`docs/fxts_risk/ARCHITECTURE.md`, "The close plan").
- **`close_id` is the thing this service owns; `command_id` is not.** Reusing the close id
  is what lets trading recognize a retry after an unconfirmed publish; a fresh `command_id`
  each attempt is what stops that retry being refused `STALE_COMMAND`. `user_id` is the
  zero UUID, because this service has no idea who owns an account
  (`docs/adr/fxts_risk/0002`).
- **A trade event refreshes, it does not apply.** Trading commits before it publishes, but
  an event describes its own command, so an old receipt could liquidate an account that is
  already funded. The authoritative state comes from a read of the primary — a standby is
  rejected inside the transaction, because a lagging replica can answer from before the
  command.
- **Claims are per `order_id`, and one order closes once.** A retriable refusal
  (`QUOTE_STALE`, `NO_QUOTE`, `INTERNAL`, `STALE_COMMAND`, `FUTURE_TIMESTAMP`) keeps the
  claim and clears its cooldown; a permanent one (`ORDER_NOT_OPEN`, `ORDER_CONFLICT`,
  `ACCOUNT_NOT_FOUND`, `ACCOUNT_DELETED`) removes the position from the view, because
  trading knows something about that order this process does not.
- **A missing event is repaired by reconcile, not by trust.** Startup, `SYNC_INTERVAL` and
  a lost consumer assignment each re-read the two views, check
  `quota = balance − Σ margin`, and count drift when it disagrees
  (`docs/adr/fxts_risk/0001`) — the same recovery the user flow relies on, from the other
  side.

## What both flows share

- At-least-once in both directions, with the row's own natural key as the idempotency key
  (`docs/adr/fxts_trading/0001`). Nothing in `fxts_common` mints an id.
- Commit, then publish, then acknowledge — never the other order, so an event is never
  published for work that is not durable and durability never depends on a publish.
- Every answer is one event on `fx.trades`, keyed by `account_id`, so one account's answers
  arrive in order and two accounts' interleave freely.
- Postgres is the serialization point (`docs/adr/fxts_trading/0002`). Partitioning is for
  ordering and locality, never for correctness, and neither the gateway nor the risk engine
  can write a trading row: they read three views under read-only roles
  (`docs/adr/fxts_trading/0012`, `docs/adr/fxts_trading/0013`).
