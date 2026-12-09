// Package copytrade records orders placed as a copy of a followed trader's order in routing's own Postgres, so copied
// volume can be counted per app. Open writes an order once as pending under its venue and Idempotency-Key, Close marks
// it placed or skipped, and Volume adds up what an app's customers copied over the last days. A retry never counts twice.
package copytrade

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/uptrace/bun"
)

// These are the states of a copied order: waiting for the venue, taken by the venue, and refused or certainly failed.
const (
	Pending = "pending"
	Placed  = "placed"
	Skipped = "skipped"
)

var ErrBadNotional = errors.New("copytrade: notional is not a non-negative number")

// Order is one copied order: the app and key that name it across retries, the trader and order it copies, where it trades and what it was priced at in USD.
type Order struct {
	AppID         int
	Key           string
	TraderID      string
	LeaderOrderID string
	Account       string
	Venue         string
	Symbol        string
	NotionalUSD   string
}

// Volume is what an app's customers copied over a window: the USD and number of placed orders and the number skipped.
type Volume struct {
	CopiedVolumeUSD string
	CopiedOrders    int
	SkippedOrders   int
}

// Store keeps copied orders in Postgres.
type Store struct {
	db  bun.IDB
	now func() time.Time
}

// New returns a store on db.
func New(db bun.IDB) *Store {
	return &Store{db: db, now: time.Now}
}

// Open records a copied order as pending before it is sent; an order already recorded under the same key is left as it is.
func (s *Store) Open(ctx context.Context, o Order) error {
	notional, err := usd(o.NotionalUSD)
	if err != nil {
		return err
	}
	_, err = s.db.NewRaw(
		"insert into copy_order (app_id, order_key, copy_trader_id, leader_order_id, account, venue, symbol, notional_usd, status) values (?, ?, ?::uuid, ?, ?, ?, ?, ?::numeric, ?) on conflict do nothing",
		o.AppID, o.Key, o.TraderID, o.LeaderOrderID, o.Account, o.Venue, o.Symbol, notional, Pending).Exec(ctx)
	if err != nil {
		return fmt.Errorf("copytrade: record order: %w", err)
	}
	return nil
}

// Close marks a recorded order placed, with what it was priced at, or skipped. A placed order stays placed, and only a pending order can be skipped, so a retry that goes through after a failure counts as placed once.
func (s *Store) Close(ctx context.Context, o Order, status string) error {
	var err error
	switch status {
	case Placed:
		var notional string
		if notional, err = usd(o.NotionalUSD); err != nil {
			return err
		}
		_, err = s.db.NewRaw(
			"update copy_order set status = ?, notional_usd = ?::numeric, updated_at = now() where app_id = ? and order_key = ? and status <> ?",
			Placed, notional, o.AppID, o.Key, Placed).Exec(ctx)
	case Skipped:
		_, err = s.db.NewRaw(
			"update copy_order set status = ?, updated_at = now() where app_id = ? and order_key = ? and status = ?",
			Skipped, o.AppID, o.Key, Pending).Exec(ctx)
	default:
		return fmt.Errorf("copytrade: unknown status %q", status)
	}
	if err != nil {
		return fmt.Errorf("copytrade: mark order %s: %w", status, err)
	}
	return nil
}

// Volume adds up an app's copied orders recorded over the last days: the USD and count of those placed and the count of those skipped.
func (s *Store) Volume(ctx context.Context, appID, days int) (Volume, error) {
	since := s.now().UTC().AddDate(0, 0, -days)
	var placed struct {
		Total  string `bun:"total"`
		Orders int    `bun:"orders"`
	}
	err := s.db.NewRaw(
		"select coalesce(sum(o.notional_usd), 0) as total, count(*) as orders from copy_order o where o.app_id = ? and o.status = ? and o.created_at >= ?",
		appID, Placed, since).Scan(ctx, &placed)
	if err != nil {
		return Volume{}, fmt.Errorf("copytrade: add up placed orders: %w", err)
	}
	var skipped int
	err = s.db.NewRaw(
		"select count(*) from copy_order o where o.app_id = ? and o.status = ? and o.created_at >= ?",
		appID, Skipped, since).Scan(ctx, &skipped)
	if err != nil {
		return Volume{}, fmt.Errorf("copytrade: count skipped orders: %w", err)
	}
	total, ok := new(big.Rat).SetString(placed.Total)
	if !ok {
		return Volume{}, fmt.Errorf("copytrade: volume %q is not a number", placed.Total)
	}
	return Volume{CopiedVolumeUSD: total.FloatString(2), CopiedOrders: placed.Orders, SkippedOrders: skipped}, nil
}

// usd checks a USD amount is a non-negative number and returns it as Postgres reads it; an empty amount is zero.
func usd(amount string) (string, error) {
	if amount == "" {
		return "0", nil
	}
	r, ok := new(big.Rat).SetString(amount)
	if !ok || r.Sign() < 0 {
		return "", fmt.Errorf("%w: %q", ErrBadNotional, amount)
	}
	return r.FloatString(18), nil
}
