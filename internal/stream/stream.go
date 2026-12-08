// Package stream serves the routing service's WebSocket at GET /v1/ws: callers sign in, subscribe to market and account
// channels, and shared pollers ask the venue clients for fresh data and push each change to every subscriber.
package stream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Path is the URL the WebSocket is served on.
const Path = "/v1/ws"

// These are the channels a caller can subscribe to.
const (
	ChannelTicker    = "ticker"
	ChannelOrderBook = "orderbook"
	ChannelTrades    = "trades"
	ChannelCandles   = "candles"
	ChannelOrders    = "orders"
	ChannelFills     = "fills"
	ChannelAccount   = "account"
)

// These are the error codes only the stream sends; every other code is the one the REST API uses.
const (
	CodeTooManySubscriptions = "too_many_subscriptions"
	CodeTooManyConnections   = "too_many_connections"
	CodeAuthTimeout          = "auth_timeout"
	CodeShuttingDown         = "shutting_down"
)

// Config holds the WebSocket's poll intervals, limits and timeouts, read from the environment.
type Config struct {
	TickerInterval       time.Duration `env:"STREAM_TICKER_INTERVAL" envDefault:"1s"`
	OrderBookInterval    time.Duration `env:"STREAM_ORDERBOOK_INTERVAL" envDefault:"1s"`
	TradesInterval       time.Duration `env:"STREAM_TRADES_INTERVAL" envDefault:"2s"`
	CandlesInterval      time.Duration `env:"STREAM_CANDLES_INTERVAL" envDefault:"2s"`
	AccountInterval      time.Duration `env:"STREAM_ACCOUNT_INTERVAL" envDefault:"2s"`
	CandleLookback       time.Duration `env:"STREAM_CANDLE_LOOKBACK" envDefault:"1h"`
	CallTimeout          time.Duration `env:"STREAM_CALL_TIMEOUT" envDefault:"10s"`
	AuthTimeout          time.Duration `env:"STREAM_AUTH_TIMEOUT" envDefault:"5s"`
	PingInterval         time.Duration `env:"STREAM_PING_INTERVAL" envDefault:"20s"`
	WriteTimeout         time.Duration `env:"STREAM_WRITE_TIMEOUT" envDefault:"10s"`
	ReadLimit            int64         `env:"STREAM_READ_LIMIT_BYTES" envDefault:"4096"`
	SendBuffer           int           `env:"STREAM_SEND_BUFFER" envDefault:"64"`
	MaxSubscriptions     int           `env:"STREAM_MAX_SUBSCRIPTIONS" envDefault:"50"`
	MaxConnsPerPrincipal int           `env:"STREAM_MAX_CONNECTIONS_PER_PRINCIPAL" envDefault:"10"`
	MaxConnections       int           `env:"STREAM_MAX_CONNECTIONS" envDefault:"10000"`
}

// Validate checks that every interval, timeout and limit is positive.
func (c Config) Validate() error {
	var errs []error
	for _, f := range []struct {
		name string
		v    int64
	}{
		{"STREAM_TICKER_INTERVAL", int64(c.TickerInterval)},
		{"STREAM_ORDERBOOK_INTERVAL", int64(c.OrderBookInterval)},
		{"STREAM_TRADES_INTERVAL", int64(c.TradesInterval)},
		{"STREAM_CANDLES_INTERVAL", int64(c.CandlesInterval)},
		{"STREAM_ACCOUNT_INTERVAL", int64(c.AccountInterval)},
		{"STREAM_CANDLE_LOOKBACK", int64(c.CandleLookback)},
		{"STREAM_CALL_TIMEOUT", int64(c.CallTimeout)},
		{"STREAM_AUTH_TIMEOUT", int64(c.AuthTimeout)},
		{"STREAM_PING_INTERVAL", int64(c.PingInterval)},
		{"STREAM_WRITE_TIMEOUT", int64(c.WriteTimeout)},
		{"STREAM_READ_LIMIT_BYTES", c.ReadLimit},
		{"STREAM_SEND_BUFFER", int64(c.SendBuffer)},
		{"STREAM_MAX_SUBSCRIPTIONS", int64(c.MaxSubscriptions)},
		{"STREAM_MAX_CONNECTIONS_PER_PRINCIPAL", int64(c.MaxConnsPerPrincipal)},
		{"STREAM_MAX_CONNECTIONS", int64(c.MaxConnections)},
	} {
		if f.v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", f.name))
		}
	}
	return errors.Join(errs...)
}

// Principal is a signed-in caller: who it is for the connection cap, which scopes it holds and which accounts it owns.
type Principal interface {
	Principal() string
	Allow(scope string) error
	Authorize(ctx context.Context, account string) error
}

// Auth signs callers in: Guard checks an Authorization header, From reads who it let in, Verify checks a first-frame token.
type Auth struct {
	Guard  gin.HandlerFunc
	From   func(c *gin.Context) (Principal, bool)
	Verify func(ctx context.Context, req apikey.Request) (Principal, error)
}

// KeyAuth signs stream callers in like the REST routes: the shared login guard for a header, the key check for a frame.
func KeyAuth(guard gin.HandlerFunc, keys *keyauth.Authenticator) Auth {
	return Auth{
		Guard: guard,
		From: func(c *gin.Context) (Principal, bool) {
			caller, ok := keyauth.CallerFrom(c)
			return caller, ok
		},
		Verify: func(ctx context.Context, req apikey.Request) (Principal, error) {
			caller, err := keys.VerifyToken(ctx, req)
			if err != nil {
				return nil, err
			}
			return caller, nil
		},
	}
}

// Deps holds what the hub needs besides its settings: the venues, sign-in, the REST page sizes it reuses and a logger.
type Deps struct {
	Clients map[venue.Name]venue.Client
	Auth    Auth
	Depth   int
	Limit   int
	Log     *zap.Logger
}

// Hub owns every WebSocket connection and every shared poller in the process.
type Hub struct {
	cfg     Config
	deps    Deps
	log     *zap.Logger
	errors  *httperror.Mapper
	ctx     context.Context
	stop    context.CancelFunc
	conns   sync.WaitGroup
	polls   sync.WaitGroup
	mu      sync.Mutex
	closing bool
	clients map[*session]struct{}
	callers map[string]int
	pollers map[pollKey]*poller
}

// New creates a hub with no connections; call Close when the server stops.
func New(cfg Config, deps Deps) *Hub {
	ctx, stop := context.WithCancel(context.Background())
	log := deps.Log
	if log == nil {
		log = zap.NewNop()
	}
	return &Hub{
		cfg:     cfg,
		deps:    deps,
		log:     log.Named("stream"),
		errors:  httpapi.NewErrorMapper(),
		ctx:     ctx,
		stop:    stop,
		clients: map[*session]struct{}{},
		callers: map[string]int{},
		pollers: map[pollKey]*poller{},
	}
}

// Handler upgrades the request to a WebSocket and serves it until either side closes.
// @Summary Stream market and account data
// @Description Opens a WebSocket for live market and account data.
// @Description
// @Description Sign in with an `Authorization: Bearer` header on the upgrade. A browser can instead send an `auth` message with its key first, within 5 seconds.
// @Description
// @Description | `op` | What it does |
// @Description | --- | --- |
// @Description | `auth` | Signs in with `token`. Must be the first message when no header was sent. |
// @Description | `subscribe` | Starts a channel. Echo an `id` to match the response. |
// @Description | `unsubscribe` | Stops a channel. Takes the same fields as `subscribe`. |
// @Description | `ping` | Asks the server to answer `pong`. |
// @Description
// @Description | Channel | Fields | Needs |
// @Description | --- | --- | --- |
// @Description | `ticker`, `orderbook`, `trades` | `venue`, `symbol` | `markets:read` |
// @Description | `candles` | `venue`, `symbol`, `interval` | `markets:read` |
// @Description | `orders`, `fills`, `account` | `venue`, `account` | `trading:read` |
// @Description
// @Description | Server `type` | Meaning |
// @Description | --- | --- |
// @Description | `subscribed`, `unsubscribed` | Confirms your `op`, with its `id`. |
// @Description | `error` | Refuses an `op`, with `code` and `message`. |
// @Description | `pong` | Answers your `ping`. |
// @Description | A channel name | Data. `data` holds the matching REST response, `ts` the time in Unix milliseconds, and `candles` frames carry their `interval`. |
// @Description
// @Description - A new subscription gets the latest snapshot at once, then a frame only when the data changes.
// @Description - Account channels need a wallet of one of your customers.
// @Description - Limits: 50 subscriptions per connection and 10 connections per app.
// @Description - The server pings every 20 seconds. It closes a client that cannot keep up, or whose first message is not `auth` when it must be, with code `1008`.
// @Tags stream
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param Authorization header string false "Bearer API key or JWT; omit it to sign in with the first message"
// @Param message body ClientMessage false "Shape of the frames the client sends after the upgrade (not an HTTP body)"
// @Success 101 {object} ServerMessage "Switching Protocols; the frames the server sends have this shape"
// @Failure 400 {string} string "Not a WebSocket upgrade"
// @Failure 401 {object} httperror.Response "Invalid token in the Authorization header"
// @Failure 403 {object} httperror.Response "Key refused for this address or website"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, or too many connections for this caller"
// @Failure 503 {object} httperror.Response "Server is shutting down or at its connection limit"
// @Router /v1/ws [get]
func (h *Hub) Handler(c *gin.Context) {
	var p Principal
	if c.GetHeader("Authorization") != "" {
		h.deps.Auth.Guard(c)
		if c.IsAborted() {
			return
		}
		var ok bool
		if p, ok = h.deps.Auth.From(c); !ok {
			httperror.Write(c, httperror.Unauthorized("unauthorized"))
			return
		}
	}
	s, err := h.admit(c, p)
	if err != nil {
		h.errors.Handle(c, err, h.log)
		return
	}
	defer h.leave(s)
	ws, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		h.log.Debug("websocket upgrade refused", zap.Error(err))
		return
	}
	s.serve(ws)
}

// admit registers a new connection, refusing it while shutting down, at the process cap or over the caller's cap.
func (h *Hub) admit(c *gin.Context, p Principal) (*session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return nil, httperror.New(http.StatusServiceUnavailable, CodeShuttingDown, "the stream is shutting down")
	}
	if len(h.clients) >= h.cfg.MaxConnections {
		return nil, httperror.New(http.StatusServiceUnavailable, CodeTooManyConnections, "the stream is at its connection limit")
	}
	s := newSession(h, c)
	if p != nil {
		if err := h.claimLocked(s, p); err != nil {
			s.cancelWrites()
			return nil, err
		}
	}
	h.clients[s] = struct{}{}
	h.conns.Add(1)
	return s, nil
}

// claimLocked counts the connection against its caller's cap and marks it signed in; the caller holds h.mu.
func (h *Hub) claimLocked(s *session, p Principal) error {
	id := p.Principal()
	if h.callers[id] >= h.cfg.MaxConnsPerPrincipal {
		return httperror.New(http.StatusTooManyRequests, CodeTooManyConnections, "too many open connections for this caller")
	}
	h.callers[id]++
	s.principal = p
	s.principalID = id
	s.authed.Store(true)
	return nil
}

// claim is claimLocked for a connection that signs in with its first message.
func (h *Hub) claim(s *session, p Principal) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.claimLocked(s, p)
}

// leave drops a finished connection's subscriptions, stops pollers nobody else uses and frees its cap slots.
func (h *Hub) leave(s *session) {
	h.mu.Lock()
	s.removed = true
	for key := range s.subs {
		h.dropLocked(s, key)
	}
	delete(h.clients, s)
	if s.principalID != "" {
		h.callers[s.principalID]--
		if h.callers[s.principalID] <= 0 {
			delete(h.callers, s.principalID)
		}
	}
	h.mu.Unlock()
	s.cancelWrites()
	h.conns.Done()
}

// Close says goodbye to every client, waits for connections and pollers to end, and cuts them off when ctx ends first.
func (h *Hub) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closing = true
	for s := range h.clients {
		s.kill(websocket.StatusGoingAway, "server shutting down", endNow)
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() {
		h.conns.Wait()
		h.stop()
		h.polls.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		h.stop()
		<-done
		return fmt.Errorf("stream: close: %w", ctx.Err())
	}
}

// publicError turns an error into the code and message safe to send in an error frame.
func (h *Hub) publicError(err error) (string, string) {
	he := h.errors.Map(err)
	if he.Status >= http.StatusInternalServerError {
		h.log.Warn("stream request failed", zap.Error(err), zap.Int("status", he.Status), zap.String("code", he.Code))
		return he.Code, http.StatusText(he.Status)
	}
	return he.Code, he.Message
}
