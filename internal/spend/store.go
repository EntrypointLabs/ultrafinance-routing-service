// Package spend counts each agent's orders in USD per UTC day in routing's own Postgres. Reserve adds an order to its
// agent's day only while the day stays within the agent's daily limit, counts a retry of the same order once, and
// Release gives back what an order took when it certainly failed. Old rows are deleted by Run.
package spend

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/uptrace/bun"
	"go.uber.org/zap"
)

// These are how long order rows are kept and how often old rows are deleted.
const (
	DefaultKeep  = 30 * 24 * time.Hour
	pruneEvery   = time.Hour
	centsDivisor = 100
)

var ErrBadAmount = errors.New("spend: amount or limit is not a non-negative number")

// Order is one agent order to count: its agent, the key that names it across retries, the most USD it can spend and the agent's daily limit in USD.
type Order struct {
	AgentID   string
	Key       string
	AmountUSD string
	LimitUSD  string
}

// LimitError says an order was refused because it would take its agent's day past the daily limit.
type LimitError struct {
	AmountUSD    string
	LimitUSD     string
	RemainingUSD string
}

// Error says how much the order needed and how much of the daily limit is left.
func (e *LimitError) Error() string {
	return fmt.Sprintf("this order needs %s USD but only %s USD of the agent's %s USD daily limit is left today (UTC)", e.AmountUSD, e.RemainingUSD, e.LimitUSD)
}

// Store counts agent spending in Postgres.
type Store struct {
	db   bun.IDB
	keep time.Duration
	log  *zap.Logger
	now  func() time.Time
}

// New returns a store that keeps order rows for keep, or DefaultKeep when keep is not positive.
func New(db bun.IDB, keep time.Duration, log *zap.Logger) *Store {
	if keep <= 0 {
		keep = DefaultKeep
	}
	if log == nil {
		log = zap.NewNop()
	}
	return &Store{db: db, keep: keep, log: log, now: time.Now}
}

// Reserve counts an order against its agent's UTC day. It reports true when this call counted it, false when it spends nothing or a retry of the same order already counted it, and a *LimitError when the day has too little left.
func (s *Store) Reserve(ctx context.Context, o Order) (bool, error) {
	amount, err := Cents(o.AmountUSD, true)
	if err != nil {
		return false, err
	}
	limit, err := Cents(o.LimitUSD, false)
	if err != nil {
		return false, err
	}
	if amount.Sign() == 0 {
		return false, nil
	}
	day := s.now().UTC().Format(time.DateOnly)
	counted := false
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewRaw(
			"insert into agent_spend_order (agent_id, order_key, day, amount_usd) values (?, ?, ?::date, ?::numeric) on conflict do nothing",
			o.AgentID, o.Key, day, Money(amount)).Exec(ctx)
		if err != nil {
			return fmt.Errorf("spend: record order: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if _, err := tx.NewRaw(
			"insert into agent_spend_day (agent_id, day) values (?, ?::date) on conflict do nothing",
			o.AgentID, day).Exec(ctx); err != nil {
			return fmt.Errorf("spend: open day: %w", err)
		}
		res, err = tx.NewRaw(
			"update agent_spend_day set spent_usd = spent_usd + ?::numeric, updated_at = now() where agent_id = ? and day = ?::date and spent_usd + ?::numeric <= ?::numeric",
			Money(amount), o.AgentID, day, Money(amount), Money(limit)).Exec(ctx)
		if err != nil {
			return fmt.Errorf("spend: add to day: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			counted = true
			return nil
		}
		return s.refusal(ctx, tx, o.AgentID, day, amount, limit)
	})
	return counted, err
}

// refusal reads what an agent has spent today and explains how much of its limit is left.
func (s *Store) refusal(ctx context.Context, tx bun.Tx, agentID, day string, amount, limit *big.Rat) error {
	var spent string
	if err := tx.NewRaw("select spent_usd from agent_spend_day where agent_id = ? and day = ?::date", agentID, day).Scan(ctx, &spent); err != nil {
		return fmt.Errorf("spend: read day: %w", err)
	}
	used, ok := new(big.Rat).SetString(spent)
	if !ok {
		return fmt.Errorf("spend: day total %q is not a number", spent)
	}
	left := new(big.Rat).Sub(limit, used)
	if left.Sign() < 0 {
		left.SetInt64(0)
	}
	return &LimitError{AmountUSD: Money(amount), LimitUSD: Money(limit), RemainingUSD: Money(left)}
}

// Release gives back what an order counted, for an order that certainly failed; an order that counted nothing is left alone.
func (s *Store) Release(ctx context.Context, agentID, key string) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var taken struct {
			Day       time.Time `bun:"day"`
			AmountUSD string    `bun:"amount_usd"`
		}
		err := tx.NewRaw("delete from agent_spend_order where agent_id = ? and order_key = ? returning day, amount_usd", agentID, key).Scan(ctx, &taken)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("spend: drop order: %w", err)
		}
		if _, err := tx.NewRaw(
			"update agent_spend_day set spent_usd = spent_usd - ?::numeric, updated_at = now() where agent_id = ? and day = ?::date",
			taken.AmountUSD, agentID, taken.Day.Format(time.DateOnly)).Exec(ctx); err != nil {
			return fmt.Errorf("spend: take off day: %w", err)
		}
		return nil
	})
}

// Run deletes order and day rows older than the keep period, once now and then every hour, until ctx ends.
func (s *Store) Run(ctx context.Context) {
	tick := time.NewTicker(pruneEvery)
	defer tick.Stop()
	for {
		if err := s.prune(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("agent spend cleanup failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// SpentToday returns what each of the given agents has counted on the current UTC day, as that day and a USD amount per agent; agents with nothing counted are left out.
func (s *Store) SpentToday(ctx context.Context, agentIDs []string) (string, map[string]string, error) {
	day := s.now().UTC().Format(time.DateOnly)
	spent := make(map[string]string, len(agentIDs))
	if len(agentIDs) == 0 {
		return day, spent, nil
	}
	var rows []struct {
		AgentID  string `bun:"agent_id"`
		SpentUSD string `bun:"spent_usd"`
	}
	err := s.db.NewRaw(
		"select d.agent_id, d.spent_usd from agent_spend_day d where d.day = ?::date and d.agent_id in (?)",
		day, bun.In(agentIDs)).Scan(ctx, &rows)
	if err != nil {
		return "", nil, fmt.Errorf("spend: read agents' day: %w", err)
	}
	for _, r := range rows {
		amount, err := Cents(r.SpentUSD, false)
		if err != nil {
			return "", nil, err
		}
		spent[r.AgentID] = Money(amount)
	}
	return day, spent, nil
}

// prune deletes order and day rows from before the keep period.
func (s *Store) prune(ctx context.Context) error {
	before := s.now().UTC().Add(-s.keep).Format(time.DateOnly)
	if _, err := s.db.NewRaw("delete from agent_spend_order where day < ?::date", before).Exec(ctx); err != nil {
		return fmt.Errorf("spend: prune orders: %w", err)
	}
	if _, err := s.db.NewRaw("delete from agent_spend_day where day < ?::date", before).Exec(ctx); err != nil {
		return fmt.Errorf("spend: prune days: %w", err)
	}
	return nil
}

// Cents reads a non-negative USD amount and rounds it to whole cents, up when up is set so an order never counts for less than it can spend, down otherwise.
func Cents(amount string, up bool) (*big.Rat, error) {
	r, ok := new(big.Rat).SetString(amount)
	if !ok || r.Sign() < 0 {
		return nil, fmt.Errorf("%w: %q", ErrBadAmount, amount)
	}
	r.Mul(r, big.NewRat(centsDivisor, 1))
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if up && m.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return new(big.Rat).SetFrac(q, big.NewInt(centsDivisor)), nil
}

// Money writes a USD amount with two decimals.
func Money(r *big.Rat) string {
	return r.FloatString(2)
}
