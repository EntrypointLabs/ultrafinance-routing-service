// One WebSocket connection: a reader that handles the client's ops, a writer that drains a bounded send queue and
// pings, and kill, which ends both with a close code. A client whose queue fills is closed instead of buffered.

package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// ClientMessage is a frame the client sends: auth, subscribe, unsubscribe or ping.
type ClientMessage struct {
	Op       string `json:"op" enums:"auth,subscribe,unsubscribe,ping"`
	ID       string `json:"id,omitempty"`
	Token    string `json:"token,omitempty"`
	Channel  string `json:"channel,omitempty" enums:"ticker,orderbook,trades,candles,orders,fills,account"`
	Venue    string `json:"venue,omitempty"`
	Symbol   string `json:"symbol,omitempty"`
	Account  string `json:"account,omitempty"`
	Interval string `json:"interval,omitempty"`
}

// ServerMessage is a frame the server sends: subscribed, unsubscribed, error, pong, or data named after its channel.
type ServerMessage struct {
	Type     string          `json:"type"`
	ID       string          `json:"id,omitempty"`
	Code     string          `json:"code,omitempty"`
	Message  string          `json:"message,omitempty"`
	Venue    string          `json:"venue,omitempty"`
	Symbol   string          `json:"symbol,omitempty"`
	Account  string          `json:"account,omitempty"`
	Interval string          `json:"interval,omitempty"`
	Data     json.RawMessage `json:"data,omitempty" swaggertype:"object"`
	TS       int64           `json:"ts,omitempty"`
}

// These are the server frame types that are not data.
const (
	typeSubscribed   = "subscribed"
	typeUnsubscribed = "unsubscribed"
	typeError        = "error"
	typePong         = "pong"
)

// These are the ops a client may send.
const (
	opAuth        = "auth"
	opSubscribe   = "subscribe"
	opUnsubscribe = "unsubscribe"
	opPing        = "ping"
)

// session is one open WebSocket connection and what it is subscribed to.
type session struct {
	hub          *Hub
	origin       string
	bundleID     string
	ip           string
	send         chan []byte
	done         chan struct{}
	once         sync.Once
	code         websocket.StatusCode
	reason       string
	ending       ending
	writeCtx     context.Context
	cancelWrites context.CancelFunc
	authed       atomic.Bool
	principal    Principal
	principalID  string
	subs         map[pollKey]string
	removed      bool
}

// newSession creates a connection that remembers where the upgrade request came from, for first-message sign-in.
func newSession(h *Hub, c *gin.Context) *session {
	ctx, cancel := context.WithCancel(h.ctx)
	return &session{
		hub:          h,
		origin:       c.GetHeader("Origin"),
		bundleID:     c.GetHeader(apikey.BundleIDHeader),
		ip:           c.ClientIP(),
		send:         make(chan []byte, h.cfg.SendBuffer),
		done:         make(chan struct{}),
		writeCtx:     ctx,
		cancelWrites: cancel,
		subs:         map[pollKey]string{},
	}
}

// ending says how a connection ends: what happens to queued frames and to a write in progress.
type ending int

// These are the ways a connection can end.
const (
	endNow ending = iota
	endAfterQueue
	endCutOff
)

// kill ends the connection once with the given close code and ending, and reports whether this call ended it.
func (s *session) kill(code websocket.StatusCode, reason string, how ending) bool {
	killed := false
	s.once.Do(func() {
		s.code, s.reason, s.ending = code, reason, how
		close(s.done)
		if how == endCutOff {
			s.cancelWrites()
		}
		killed = true
	})
	return killed
}

// enqueue queues a frame without waiting, and closes a client whose queue is already full.
func (s *session) enqueue(frame []byte) {
	select {
	case <-s.done:
		return
	default:
	}
	select {
	case s.send <- frame:
	default:
		if s.kill(websocket.StatusPolicyViolation, "slow consumer", endCutOff) {
			s.hub.log.Warn("slow consumer disconnected", zap.String("principal", s.principalID), zap.String("ip", s.ip))
		}
	}
}

// reply queues a frame built from msg.
func (s *session) reply(msg ServerMessage) {
	frame, err := json.Marshal(msg)
	if err != nil {
		s.hub.log.Error("encoding frame", zap.Error(err))
		return
	}
	s.enqueue(frame)
}

// replyError queues an error frame for the request with the given id.
func (s *session) replyError(id string, err error) {
	code, msg := s.hub.publicError(err)
	s.reply(ServerMessage{Type: typeError, ID: id, Code: code, Message: msg})
}

// refuse sends an error frame and then closes the connection with a policy close code.
func (s *session) refuse(id string, err error, code websocket.StatusCode, reason string) {
	s.replyError(id, err)
	s.kill(code, reason, endAfterQueue)
}

// serve runs the connection until either side ends it, then closes the socket and waits for the reader.
func (s *session) serve(ws *websocket.Conn) {
	ws.SetReadLimit(s.hub.cfg.ReadLimit)
	if !s.authed.Load() {
		timer := time.AfterFunc(s.hub.cfg.AuthTimeout, func() {
			if !s.authed.Load() {
				s.refuse("", httperror.New(http.StatusUnauthorized, CodeAuthTimeout, "send {\"op\":\"auth\"} first"), websocket.StatusPolicyViolation, "auth timeout")
			}
		})
		defer timer.Stop()
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		s.readLoop(ws)
	}()
	s.writeLoop(ws)
	if err := ws.Close(s.code, s.reason); err != nil {
		s.hub.log.Debug("websocket close", zap.Error(err))
	}
	<-readDone
}

// readLoop reads and handles client frames until the socket fails or closes.
func (s *session) readLoop(ws *websocket.Conn) {
	for {
		typ, data, err := ws.Read(s.hub.ctx)
		if err != nil {
			s.kill(websocket.StatusNormalClosure, "", endNow)
			return
		}
		if typ != websocket.MessageText {
			s.replyError("", httperror.BadRequest("frames must be JSON text"))
			continue
		}
		var m ClientMessage
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&m); err != nil {
			s.replyError("", httperror.BadRequest("invalid JSON frame: "+err.Error()))
			continue
		}
		s.handle(m)
	}
}

// handle runs one client op: sign-in must come first, then subscribe, unsubscribe and ping.
func (s *session) handle(m ClientMessage) {
	if m.Op == opAuth {
		s.authenticate(m)
		return
	}
	if !s.authed.Load() {
		s.refuse(m.ID, httperror.Unauthorized("send {\"op\":\"auth\"} first"), websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	switch m.Op {
	case opPing:
		s.reply(ServerMessage{Type: typePong})
	case opSubscribe:
		s.subscribe(m)
	case opUnsubscribe:
		s.unsubscribe(m)
	default:
		s.replyError(m.ID, httperror.BadRequest("op must be auth, subscribe, unsubscribe or ping"))
	}
}

// authenticate signs the connection in with the token in the first message.
func (s *session) authenticate(m ClientMessage) {
	if s.authed.Load() {
		s.replyError(m.ID, httperror.BadRequest("already signed in"))
		return
	}
	if strings.TrimSpace(m.Token) == "" {
		s.refuse(m.ID, httperror.Unauthorized("token is required"), websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	ctx, cancel := context.WithTimeout(s.hub.ctx, s.hub.cfg.CallTimeout)
	defer cancel()
	p, err := s.hub.deps.Auth.Verify(ctx, apikey.Request{Token: m.Token, Origin: s.origin, BundleID: s.bundleID, IP: s.ip})
	if err != nil {
		s.refuse(m.ID, err, websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	if err := s.hub.claim(s, p); err != nil {
		s.refuse(m.ID, err, websocket.StatusTryAgainLater, "too many connections")
	}
}

// subscribe checks the request and the caller's rights, then joins the shared poller for it.
func (s *session) subscribe(m ClientMessage) {
	key, spec, err := s.hub.parse(m)
	if err != nil {
		s.replyError(m.ID, err)
		return
	}
	if err := s.principal.Allow(spec.scope); err != nil {
		s.replyError(m.ID, err)
		return
	}
	if spec.account {
		ctx, cancel := context.WithTimeout(s.hub.ctx, s.hub.cfg.CallTimeout)
		err := s.principal.Authorize(ctx, key.target)
		cancel()
		if err != nil {
			s.replyError(m.ID, err)
			return
		}
	}
	if err := s.hub.subscribe(s, key, m.ID); err != nil {
		s.replyError(m.ID, err)
	}
}

// unsubscribe leaves the subscription named by the same fields; leaving one that is not open still succeeds.
func (s *session) unsubscribe(m ClientMessage) {
	key, _, err := s.hub.parse(m)
	if err != nil {
		s.replyError(m.ID, err)
		return
	}
	s.hub.unsubscribe(s, key, m.ID)
}

// writeLoop sends queued frames and pings until the connection is killed or a write fails.
func (s *session) writeLoop(ws *websocket.Conn) {
	ping := time.NewTicker(s.hub.cfg.PingInterval)
	defer ping.Stop()
	for {
		select {
		case <-s.done:
			if s.ending == endAfterQueue {
				s.drain(ws)
			}
			return
		case frame := <-s.send:
			if err := s.write(ws, frame); err != nil {
				s.kill(websocket.StatusGoingAway, "write failed", endNow)
				return
			}
		case <-ping.C:
			ctx, cancel := context.WithTimeout(s.writeCtx, s.hub.cfg.WriteTimeout)
			err := ws.Ping(ctx)
			cancel()
			if err != nil {
				s.kill(websocket.StatusPolicyViolation, "ping timeout", endCutOff)
				return
			}
		}
	}
}

// write sends one frame within the write timeout.
func (s *session) write(ws *websocket.Conn, frame []byte) error {
	ctx, cancel := context.WithTimeout(s.writeCtx, s.hub.cfg.WriteTimeout)
	defer cancel()
	return ws.Write(ctx, websocket.MessageText, frame)
}

// drain sends whatever is still queued, stopping at the first failed write.
func (s *session) drain(ws *websocket.Conn) {
	for {
		select {
		case frame := <-s.send:
			if s.write(ws, frame) != nil {
				return
			}
		default:
			return
		}
	}
}
