package spend

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/testdb"
)

// newStore returns a store on a fresh test database whose clock reads at.
func newStore(t *testing.T, at time.Time) *Store {
	t.Helper()
	s := New(testdb.New(t).DB, 0, nil)
	s.now = func() time.Time { return at }
	return s
}

// spentOn returns what an agent has counted on one UTC day, or "" when the day has no row.
func spentOn(t *testing.T, s *Store, agentID, day string) string {
	t.Helper()
	var spent []string
	require.NoError(t, s.db.NewRaw("select spent_usd::text from agent_spend_day where agent_id = ? and day = ?::date", agentID, day).Scan(context.Background(), &spent))
	if len(spent) == 0 {
		return ""
	}
	return spent[0]
}

// TestReserveUpToTheLimit checks orders count until the next would pass the limit, the refusal names what is left, an order may use the limit exactly, and other agents and days are untouched.
func TestReserveUpToTheLimit(t *testing.T) {
	ctx := context.Background()
	noon := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s := newStore(t, noon)
	agent, other := uuid.NewString(), uuid.NewString()

	counted, err := s.Reserve(ctx, Order{AgentID: agent, Key: "phoenix a", AmountUSD: "60", LimitUSD: "100"})
	require.NoError(t, err)
	require.True(t, counted)

	_, err = s.Reserve(ctx, Order{AgentID: agent, Key: "phoenix b", AmountUSD: "40.01", LimitUSD: "100"})
	limitErr, ok := err.(*LimitError)
	require.True(t, ok, "%v", err)
	assert.Equal(t, LimitError{AmountUSD: "40.01", LimitUSD: "100.00", RemainingUSD: "40.00"}, *limitErr)
	assert.Contains(t, limitErr.Error(), "only 40.00 USD of the agent's 100.00 USD daily limit is left")

	counted, err = s.Reserve(ctx, Order{AgentID: agent, Key: "phoenix b", AmountUSD: "40", LimitUSD: "100"})
	require.NoError(t, err)
	require.True(t, counted, "a refused key can be used again once the order fits")
	assert.Equal(t, "100.00", spentOn(t, s, agent, "2026-12-08"))

	counted, err = s.Reserve(ctx, Order{AgentID: other, Key: "phoenix a", AmountUSD: "100", LimitUSD: "100"})
	require.NoError(t, err)
	require.True(t, counted, "each agent has its own day")

	s.now = func() time.Time { return noon.Add(12 * time.Hour) }
	counted, err = s.Reserve(ctx, Order{AgentID: agent, Key: "phoenix c", AmountUSD: "100", LimitUSD: "100"})
	require.NoError(t, err)
	require.True(t, counted, "a new UTC day starts from zero")
	assert.Equal(t, "100.00", spentOn(t, s, agent, "2026-12-09"))
}

// TestReserveLowerLimit checks a limit lowered below what was already spent refuses everything and says nothing is left.
func TestReserveLowerLimit(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, time.Now())
	agent := uuid.NewString()
	_, err := s.Reserve(ctx, Order{AgentID: agent, Key: "k1", AmountUSD: "80", LimitUSD: "100"})
	require.NoError(t, err)
	_, err = s.Reserve(ctx, Order{AgentID: agent, Key: "k2", AmountUSD: "1", LimitUSD: "50"})
	limitErr, ok := err.(*LimitError)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "0.00", limitErr.RemainingUSD)
}

// TestReserveZeroLimitAndZeroSpend checks a zero limit refuses any spend while an order that spends nothing is never counted.
func TestReserveZeroLimitAndZeroSpend(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, time.Now())
	agent := uuid.NewString()
	_, err := s.Reserve(ctx, Order{AgentID: agent, Key: "buy", AmountUSD: "0.01", LimitUSD: "0"})
	require.IsType(t, &LimitError{}, err)
	counted, err := s.Reserve(ctx, Order{AgentID: agent, Key: "sell", AmountUSD: "0", LimitUSD: "0"})
	require.NoError(t, err)
	require.False(t, counted)
	assert.Empty(t, spentOn(t, s, agent, time.Now().UTC().Format(time.DateOnly)))
}

// TestReserveRoundsUpToCents checks a fraction of a cent counts as a whole cent and bad numbers are refused.
func TestReserveRoundsUpToCents(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, time.Now())
	agent := uuid.NewString()
	counted, err := s.Reserve(ctx, Order{AgentID: agent, Key: "tiny", AmountUSD: "0.001", LimitUSD: "1"})
	require.NoError(t, err)
	require.True(t, counted)
	assert.Equal(t, "0.01", spentOn(t, s, agent, time.Now().UTC().Format(time.DateOnly)))
	for _, bad := range []Order{
		{AgentID: agent, Key: "a", AmountUSD: "-1", LimitUSD: "1"},
		{AgentID: agent, Key: "b", AmountUSD: "x", LimitUSD: "1"},
		{AgentID: agent, Key: "c", AmountUSD: "1", LimitUSD: ""},
	} {
		_, err := s.Reserve(ctx, bad)
		require.ErrorIs(t, err, ErrBadAmount)
	}
}

// TestReserveRetryCountsOnce checks a retry of the same order, one after another or at the same moment, is counted once.
func TestReserveRetryCountsOnce(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, time.Now())
	agent := uuid.NewString()
	order := Order{AgentID: agent, Key: "hyperliquid retry", AmountUSD: "30", LimitUSD: "100"}
	var counted atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			ok, err := s.Reserve(ctx, order)
			assert.NoError(t, err)
			if ok {
				counted.Add(1)
			}
		})
	}
	wg.Wait()
	again, err := s.Reserve(ctx, order)
	require.NoError(t, err)
	assert.False(t, again)
	assert.EqualValues(t, 1, counted.Load())
	assert.Equal(t, "30.00", spentOn(t, s, agent, time.Now().UTC().Format(time.DateOnly)))
}

// TestReserveConcurrentOrdersNeverPassTheLimit checks many different orders at once count only as many as fit.
func TestReserveConcurrentOrdersNeverPassTheLimit(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, time.Now())
	agent := uuid.NewString()
	var counted, refused atomic.Int32
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			ok, err := s.Reserve(ctx, Order{AgentID: agent, Key: "order " + strconv.Itoa(i), AmountUSD: "10", LimitUSD: "105"})
			switch {
			case err == nil && ok:
				counted.Add(1)
			case err != nil:
				assert.IsType(t, &LimitError{}, err)
				refused.Add(1)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 10, counted.Load())
	assert.EqualValues(t, 30, refused.Load())
	assert.Equal(t, "100.00", spentOn(t, s, agent, time.Now().UTC().Format(time.DateOnly)))
}

// TestRelease checks a failed order gives back exactly what it took, once, on the day it was counted, so a retry counts again.
func TestRelease(t *testing.T) {
	ctx := context.Background()
	late := time.Date(2026, 12, 8, 23, 59, 0, 0, time.UTC)
	s := newStore(t, late)
	agent := uuid.NewString()
	keep := Order{AgentID: agent, Key: "kept", AmountUSD: "25", LimitUSD: "100"}
	fail := Order{AgentID: agent, Key: "failed", AmountUSD: "70", LimitUSD: "100"}
	for _, o := range []Order{keep, fail} {
		_, err := s.Reserve(ctx, o)
		require.NoError(t, err)
	}
	s.now = func() time.Time { return late.Add(time.Hour) }
	for range 2 {
		require.NoError(t, s.Release(ctx, agent, fail.Key))
	}
	require.NoError(t, s.Release(ctx, agent, "never placed"))
	assert.Equal(t, "25.00", spentOn(t, s, agent, "2026-12-08"), "the release lands on the day the order was counted")

	s.now = func() time.Time { return late }
	counted, err := s.Reserve(ctx, fail)
	require.NoError(t, err)
	require.True(t, counted, "a retry after a certain failure counts again")
	assert.Equal(t, "95.00", spentOn(t, s, agent, "2026-12-08"))
}

// TestPrune checks rows older than the keep period are deleted and newer ones stay.
func TestPrune(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	s := newStore(t, start)
	agent := uuid.NewString()
	_, err := s.Reserve(ctx, Order{AgentID: agent, Key: "old", AmountUSD: "5", LimitUSD: "10"})
	require.NoError(t, err)
	s.now = func() time.Time { return start.Add(DefaultKeep) }
	_, err = s.Reserve(ctx, Order{AgentID: agent, Key: "new", AmountUSD: "5", LimitUSD: "10"})
	require.NoError(t, err)
	s.now = func() time.Time { return start.Add(DefaultKeep + 24*time.Hour) }
	require.NoError(t, s.prune(ctx))
	assert.Empty(t, spentOn(t, s, agent, "2026-11-01"))
	assert.Equal(t, "5.00", spentOn(t, s, agent, start.Add(DefaultKeep).Format(time.DateOnly)))
	var orders int
	require.NoError(t, s.db.NewRaw("select count(*) from agent_spend_order where agent_id = ?", agent).Scan(ctx, &orders))
	assert.Equal(t, 1, orders)
}

// TestSpentToday checks the read returns what the named agents counted on the current UTC day in whole cents and leaves out agents with nothing counted, other days and agents not asked for.
func TestSpentToday(t *testing.T) {
	ctx := context.Background()
	noon := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s := newStore(t, noon)
	busy, idle, unasked := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for key, amount := range map[string]string{"phoenix a": "12.5", "phoenix b": "0.004"} {
		_, err := s.Reserve(ctx, Order{AgentID: busy, Key: key, AmountUSD: amount, LimitUSD: "100"})
		require.NoError(t, err)
	}
	_, err := s.Reserve(ctx, Order{AgentID: unasked, Key: "phoenix a", AmountUSD: "7", LimitUSD: "100"})
	require.NoError(t, err)

	day, spent, err := s.SpentToday(ctx, []string{busy, idle})
	require.NoError(t, err)
	assert.Equal(t, "2026-12-08", day)
	assert.Equal(t, map[string]string{busy: "12.51"}, spent)

	day, spent, err = s.SpentToday(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, "2026-12-08", day)
	assert.Empty(t, spent)

	s.now = func() time.Time { return noon.Add(24 * time.Hour) }
	day, spent, err = s.SpentToday(ctx, []string{busy})
	require.NoError(t, err)
	assert.Equal(t, "2026-12-09", day)
	assert.Empty(t, spent, "a new UTC day starts at nothing")
}
