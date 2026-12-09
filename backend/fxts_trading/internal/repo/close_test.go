package repo

import (
	"testing"

	"github.com/kurotail/fxts/backend/fxts_common/wire"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// These are the money assertions a close makes, without a database: which side of the
// book a position exits at, what that costs on an unchanged market, and what trading
// refuses to write. The rule itself is wire.ClosePrice, pinned in
// backend/fxts_common/wire/commands_test.go; what is pinned here is that a close row
// and the balance change it carries are computed from that rule rather than from the
// side a position opened at (docs/adr/fxts_common/0012).

// quoteAt builds a quote the way a parsed batch does: the exact text a producer sent,
// unrounded. wire.NewAmount would round to Scale on the way in and hide the rounding
// storeableCloseQuote exists to do.
func quoteAt(t *testing.T, symbol, ask, bid string) wire.Quote {
	t.Helper()
	a, err := wire.AmountOf(ask)
	require.NoError(t, err)
	b, err := wire.AmountOf(bid)
	require.NoError(t, err)
	return wire.Quote{Symbol: symbol, Ask: a, Bid: b}
}

func TestACloseIsPricedOnTheSideThePositionCanExitAt(t *testing.T) {
	q := quoteAt(t, "EURUSD", "1.08512", "1.08500")

	price, refusal := storeableCloseQuote(wire.SideBuy, q)
	require.Nil(t, refusal)
	require.Equal(t, "1.0850000000", price.StringFixed(10), "a long sells into the bid")

	price, refusal = storeableCloseQuote(wire.SideSell, q)
	require.Nil(t, refusal)
	require.Equal(t, "1.0851200000", price.StringFixed(10), "a short buys back at the ask")
}

// A market that has not moved is not a free round trip: a position pays the spread on
// the way in and again on the way out. Pricing an exit at the side it opened at let an
// account turn a position over for nothing.
func TestARoundTripPaysTheSpreadOnBothSides(t *testing.T) {
	q := quoteAt(t, "EURUSD", "1.08512", "1.08500")

	long := orderRow{Symbol: "EURUSD", Side: wire.SideBuy, Amount: 100,
		Quote: decimal.RequireFromString("1.08512")}
	price, refusal := storeableCloseQuote(long.Side, q)
	require.Nil(t, refusal)
	require.Equal(t, "-0.0120000000", realizedPnl(long, price).StringFixed(10),
		"100 units of a 0.00012 spread, against the account")

	short := orderRow{Symbol: "EURUSD", Side: wire.SideSell, Amount: 100,
		Quote: decimal.RequireFromString("1.08500")}
	price, refusal = storeableCloseQuote(short.Side, q)
	require.Nil(t, refusal)
	require.Equal(t, "-0.0120000000", realizedPnl(short, price).StringFixed(10),
		"a short pays the same spread buying back at the ask")
}

// Issue #4: the A2 position, at the numbers risk decides the liquidation on. Entry 100,
// 1000 units, the report's quote at 15:00.0 — bid 92.000, ask 92.300 — the same move the
// engine priced into Equity, so the Level and the credited loss cannot disagree.
func TestACloseCreditsTheLossTheRiskEnginePriced(t *testing.T) {
	q := quoteAt(t, "KRMUSD", "92.3000000000", "92.0000000000")
	long := orderRow{Symbol: "KRMUSD", Side: wire.SideBuy, Amount: 1000,
		Quote: decimal.RequireFromString("100.0000000000")}

	price, refusal := storeableCloseQuote(long.Side, q)
	require.Nil(t, refusal)
	require.Equal(t, "92.0000000000", price.StringFixed(10),
		"the bid, where a long can sell — the ask 300 thousandths higher is not a price it can exit at")
	require.Equal(t, "-8000.0000000000", realizedPnl(long, price).StringFixed(10),
		"1000 units of the 8 the bid says this position has lost")
}

// A close quote is written at the same ten decimal places as the open row it is
// subtracted from: an 11th decimal that neither row can store would fabricate PnL from
// a price the ledger cannot hold.
func TestACloseQuoteIsRoundedToTheLedgersPrecision(t *testing.T) {
	price, refusal := storeableCloseQuote(wire.SideBuy,
		quoteAt(t, "EURUSD", "1.08512500005", "1.08500499995"))
	require.Nil(t, refusal)
	require.Equal(t, "1.0850050000", price.StringFixed(10),
		"the bid, rounded half away from zero at the tenth decimal")

	// The only way to reach the refusal: a sub-tick price that rounds to nothing.
	// ParseQuoteBatch cannot hand over a non-positive ask or bid, so this is a market
	// that has disappeared rather than a malformed message.
	price, refusal = storeableCloseQuote(wire.SideBuy,
		quoteAt(t, "EURUSD", "0.00000000001", "0.00000000001"))
	require.NotNil(t, refusal, "a close cannot be credited at a price that rounds to zero")
	require.Equal(t, wire.CodeValidation, refusal.Code)
	require.True(t, price.IsZero())
}
