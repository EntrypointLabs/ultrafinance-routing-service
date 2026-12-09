// Shared pollers: one goroutine per (channel, venue, symbol or account, interval), counted by its subscribers across
// every connection. Each asks the venue client on its channel's interval, sends a frame only when the data changed,
// and stops when its last subscriber leaves or the venue answers with an error that retrying will not fix.

package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// maxFieldLen is the longest symbol or account a subscription may name, the same cap as a REST path value.
const maxFieldLen = 256

// maxIntervalLen is the longest candle interval a subscription may name.
const maxIntervalLen = 16

// pollKey names one shared poller; target is the symbol for market channels and the account for account channels.
type pollKey struct {
	channel  string
	venue    venue.Name
	target   string
	interval string
}

// frame returns a frame of the given type naming the key's venue, interval and symbol or account.
func (k pollKey) frame(typ string) ServerMessage {
	msg := ServerMessage{Type: typ, Venue: string(k.venue), Interval: k.interval}
	if channels[k.channel].account {
		msg.Account = k.target
	} else {
		msg.Symbol = k.target
	}
	return msg
}

// notFound says which symbol or account the venue does not know.
func (k pollKey) notFound() string {
	if channels[k.channel].account {
		return fmt.Sprintf("account %s was not found on %s", k.target, k.venue)
	}
	return fmt.Sprintf("symbol %s was not found on %s", k.target, k.venue)
}

// channelSpec says which scope a channel needs, whether it is about an account, and how often it is polled.
type channelSpec struct {
	scope   string
	account bool
	every   func(Config) time.Duration
}

// channels lists every channel a caller may subscribe to.
var channels = map[string]channelSpec{
	ChannelTicker:    {scope: apikey.ScopeMarketsRead, every: func(c Config) time.Duration { return c.TickerInterval }},
	ChannelOrderBook: {scope: apikey.ScopeMarketsRead, every: func(c Config) time.Duration { return c.OrderBookInterval }},
	ChannelTrades:    {scope: apikey.ScopeMarketsRead, every: func(c Config) time.Duration { return c.TradesInterval }},
	ChannelCandles:   {scope: apikey.ScopeMarketsRead, every: func(c Config) time.Duration { return c.CandlesInterval }},
	ChannelOrders:    {scope: apikey.ScopeTradingRead, account: true, every: func(c Config) time.Duration { return c.AccountInterval }},
	ChannelFills:     {scope: apikey.ScopeTradingRead, account: true, every: func(c Config) time.Duration { return c.AccountInterval }},
	ChannelAccount:   {scope: apikey.ScopeTradingRead, account: true, every: func(c Config) time.Duration { return c.AccountInterval }},
}

// poller is one shared poll loop and the connections that receive its frames.
type poller struct {
	key    pollKey
	client venue.Client
	every  time.Duration
	cancel context.CancelFunc
	subs   map[*session]string
	latest []byte
}

// parse checks a subscribe or unsubscribe request and returns the poller it names and its channel's rules.
func (h *Hub) parse(m ClientMessage) (pollKey, channelSpec, error) {
	spec, ok := channels[m.Channel]
	if !ok {
		return pollKey{}, channelSpec{}, httperror.BadRequest("channel must be ticker, orderbook, trades, candles, orders, fills or account")
	}
	name := venue.Name(strings.ToLower(strings.TrimSpace(m.Venue)))
	if _, ok := h.deps.Clients[name]; !ok {
		return pollKey{}, channelSpec{}, httperror.NotFound("unknown venue " + string(name))
	}
	field, value := "symbol", m.Symbol
	if spec.account {
		field, value = "account", m.Account
	}
	value = strings.TrimSpace(value)
	if value == "" || len(value) > maxFieldLen {
		return pollKey{}, channelSpec{}, httperror.BadRequest(field + " is required")
	}
	key := pollKey{channel: m.Channel, venue: name, target: value}
	if m.Channel == ChannelCandles {
		key.interval = strings.TrimSpace(m.Interval)
		if key.interval == "" || len(key.interval) > maxIntervalLen {
			return pollKey{}, channelSpec{}, httperror.BadRequest("interval is required for candles")
		}
	}
	return key, spec, nil
}

// subscribe adds the connection to the poller for key, starting it if needed, and sends the latest frame it has.
func (h *Hub) subscribe(s *session, key pollKey, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.removed {
		return nil
	}
	if _, ok := s.subs[key]; !ok && len(s.subs) >= h.cfg.MaxSubscriptions {
		return httperror.New(http.StatusTooManyRequests, CodeTooManySubscriptions, "too many subscriptions on this connection")
	}
	p, ok := h.pollers[key]
	if !ok {
		p = h.startLocked(key)
	}
	s.subs[key] = id
	p.subs[s] = id
	s.reply(ServerMessage{Type: typeSubscribed, ID: id})
	if p.latest != nil {
		s.enqueue(p.latest)
	}
	return nil
}

// unsubscribe removes the connection from the poller for key and confirms, even if it was not subscribed.
func (h *Hub) unsubscribe(s *session, key pollKey, id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := s.subs[key]; ok {
		h.dropLocked(s, key)
	}
	s.reply(ServerMessage{Type: typeUnsubscribed, ID: id})
}

// dropLocked removes one subscription and stops its poller when nobody else uses it; the caller holds h.mu.
func (h *Hub) dropLocked(s *session, key pollKey) {
	delete(s.subs, key)
	p, ok := h.pollers[key]
	if !ok {
		return
	}
	delete(p.subs, s)
	if len(p.subs) == 0 {
		delete(h.pollers, key)
		p.cancel()
	}
}

// startLocked creates and starts the poller for key; the caller holds h.mu.
func (h *Hub) startLocked(key pollKey) *poller {
	ctx, cancel := context.WithCancel(h.ctx)
	p := &poller{
		key:    key,
		client: h.deps.Clients[key.venue],
		every:  channels[key.channel].every(h.cfg),
		cancel: cancel,
		subs:   map[*session]string{},
	}
	h.pollers[key] = p
	h.polls.Go(func() { h.run(ctx, p) })
	return p
}

// run polls on the poller's interval until it is cancelled or hits an error retrying will not fix.
func (h *Hub) run(ctx context.Context, p *poller) {
	ticker := time.NewTicker(p.every)
	defer ticker.Stop()
	var last []byte
	failing := false
	for {
		var stop bool
		last, failing, stop = h.poll(ctx, p, last, failing)
		if stop {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// poll fetches once, publishes a changed result, and returns the new fingerprint, whether it is failing and whether to stop.
func (h *Hub) poll(ctx context.Context, p *poller, last []byte, failing bool) ([]byte, bool, bool) {
	callCtx, cancel := context.WithTimeout(ctx, h.cfg.CallTimeout)
	data, same, err := h.fetch(callCtx, p.client, p.key)
	cancel()
	if ctx.Err() != nil {
		return last, failing, true
	}
	if err != nil {
		return last, true, h.failed(p, err, failing)
	}
	if failing {
		h.log.Info("poller recovered", zap.String("channel", p.key.channel), zap.String("venue", string(p.key.venue)))
	}
	fingerprint, err := json.Marshal(same)
	if err != nil {
		h.log.Error("encoding poll result", zap.Error(err))
		return last, false, false
	}
	if last != nil && bytes.Equal(fingerprint, last) {
		return last, false, false
	}
	raw, err := json.Marshal(data)
	if err != nil {
		h.log.Error("encoding poll result", zap.Error(err))
		return last, false, false
	}
	msg := p.key.frame(p.key.channel)
	msg.Data, msg.TS = raw, time.Now().UnixMilli()
	frame, err := json.Marshal(msg)
	if err != nil {
		h.log.Error("encoding frame", zap.Error(err))
		return last, false, false
	}
	h.publish(p, frame)
	return fingerprint, false, false
}

// fetch calls the venue method behind the channel and returns the reply and the part compared for changes, without its time.
func (h *Hub) fetch(ctx context.Context, vc venue.Client, k pollKey) (any, any, error) {
	switch k.channel {
	case ChannelTicker:
		t, err := vc.Ticker(ctx, k.target)
		same := t
		same.Time = time.Time{}
		return t, same, err
	case ChannelOrderBook:
		b, err := vc.OrderBook(ctx, k.target, h.deps.Depth)
		same := b
		same.Time = time.Time{}
		return b, same, err
	case ChannelTrades:
		v, err := vc.Trades(ctx, k.target, h.deps.Limit)
		return v, v, err
	case ChannelCandles:
		to := time.Now().UTC()
		v, err := vc.Candles(ctx, venue.CandleRequest{Symbol: k.target, Interval: k.interval, From: to.Add(-h.cfg.CandleLookback), To: to})
		return v, v, err
	case ChannelOrders:
		v, err := vc.OpenOrders(ctx, k.target)
		return v, v, err
	case ChannelFills:
		v, err := vc.Fills(ctx, k.target, h.deps.Limit)
		return v, v, err
	default:
		a, err := vc.AccountState(ctx, k.target)
		same := a
		same.Time = time.Time{}
		return a, same, err
	}
}

// publish stores the frame as the poller's latest and queues it for every subscriber.
func (h *Hub) publish(p *poller, frame []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pollers[p.key] != p {
		return
	}
	p.latest = frame
	for s := range p.subs {
		s.enqueue(frame)
	}
}

// failed retries an upstream failure or a venue rate limit, or sends any other error to every subscriber, ends their subscriptions and stops.
func (h *Hub) failed(p *poller, err error, failing bool) bool {
	he := h.errors.Map(err)
	if he.Status == http.StatusTooManyRequests || he.Status >= http.StatusInternalServerError && he.Status != http.StatusNotImplemented {
		if !failing {
			h.log.Warn("poll failed; retrying", zap.Error(err), zap.String("channel", p.key.channel), zap.String("venue", string(p.key.venue)))
		}
		return false
	}
	reply := p.key.frame(typeError)
	reply.Code, reply.Message = h.publicError(err)
	if he.Status == http.StatusNotFound {
		reply.Message = p.key.notFound()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pollers[p.key] != p {
		return true
	}
	for s, id := range p.subs {
		delete(s.subs, p.key)
		reply.ID = id
		s.reply(reply)
	}
	delete(h.pollers, p.key)
	p.cancel()
	return true
}
