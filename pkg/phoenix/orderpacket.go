// Reads the order packet inside a Phoenix place_market_order, place_limit_order or place_limit_order_with_conditionals
// instruction, and the trigger legs of the last, of a place_attached_conditional_order or of a place_position_conditional_order.
// The Borsh layouts are copied from rise-public's rust/ix/src/order_packet.rs (matching ts/src/primitives/OrderPacket/codec.ts)
// and from rust/ix/src/conditional_order.rs's PlaceAttachedConditionalOrderData, PlacePositionConditionalOrderData and
// PlaceLimitOrderWithConditionalsData (order packet, slot u64, then the greater and less trigger options).

package phoenix

import (
	"encoding/binary"
	"errors"
)

// These are the Borsh enum tags of OrderPacketKind, in the order order_packet.rs declares them.
const (
	packetPostOnly          = 0
	packetLimit             = 1
	packetImmediateOrCancel = 2
)

// These are the Side and OrderFlags values from rust/math/src/direction.rs and rust/ix/src/types.rs.
const (
	sideBid             = 0
	sideAsk             = 1
	orderFlagReduceOnly = 128
)

// These are the Direction values a conditional order leg triggers on, from rust/ix/src/types.rs.
const (
	triggerGreater = 0
	triggerLess    = 1
)

// These are the sizes of a FifoOrderId, of a conditional order's asset id and of the slot a limit order with conditionals carries.
const (
	fifoOrderIDLen = 16
	assetIDLen     = 4
	slotLen        = 8
)

// These are the StopLossOrderKind values a conditional order leg executes as, from rust/ix/src/types.rs.
const (
	legKindIOC   = 0
	legKindLimit = 1
)

// errShortPacket says an order packet ended before all its fields were read.
var errShortPacket = errors.New("order packet too short")

// orderPacket holds the fields of a decoded order packet that we check against the request.
type orderPacket struct {
	kind         byte
	side         byte
	price        uint64
	hasPrice     bool
	baseLots     uint64
	quoteLots    uint64
	hasQuoteLots bool
	minBaseLots  uint64
	minQuoteLots uint64
	reduceOnly   bool
}

// triggerOrder is one leg of a conditional order: the slot it sits in, its trigger direction, the side it trades,
// its order kind and its trigger and execution prices in ticks.
type triggerOrder struct {
	slot           byte
	direction      byte
	side           byte
	kind           byte
	triggerTicks   uint64
	executionTicks uint64
}

// conditionalOrder holds the legs of a decoded conditional order and, for a position one, its size in lots or percent.
type conditionalOrder struct {
	triggers       []triggerOrder
	sizeLots       uint64
	hasSizeLots    bool
	sizePercent    byte
	hasSizePercent bool
}

// packetReader reads Borsh fields from the front of a byte slice, remembering the first failure.
type packetReader struct {
	b   []byte
	err error
}

// u8 reads one byte.
func (r *packetReader) u8() byte {
	if r.err != nil || len(r.b) < 1 {
		r.err = errShortPacket
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

// u64 reads a little-endian u64.
func (r *packetReader) u64() uint64 {
	if r.err != nil || len(r.b) < 8 {
		r.err = errShortPacket
		return 0
	}
	v := binary.LittleEndian.Uint64(r.b)
	r.b = r.b[8:]
	return v
}

// tag reads a Borsh Option tag and reports whether a value follows.
func (r *packetReader) tag() bool {
	switch r.u8() {
	case 0:
		return false
	case 1:
		return true
	}
	r.fail(errors.New("order packet option tag invalid"))
	return false
}

// option reads a Borsh Option<u64>: a 0 or 1 tag, then the value when the tag is 1.
func (r *packetReader) option() (uint64, bool) {
	if r.tag() {
		return r.u64(), true
	}
	return 0, false
}

// skip drops n bytes.
func (r *packetReader) skip(n int) {
	if r.err != nil || len(r.b) < n {
		r.err = errShortPacket
		return
	}
	r.b = r.b[n:]
}

// orderPacket reads an order packet, refusing an unknown kind, side or order flag.
func (r *packetReader) orderPacket() orderPacket {
	p := orderPacket{kind: r.u8(), side: r.u8()}
	switch p.kind {
	case packetPostOnly:
		p.price, p.hasPrice = r.u64(), true
		p.baseLots = r.u64()
		r.skip(16 + 1)
		r.option()
	case packetLimit:
		p.price, p.hasPrice = r.u64(), true
		p.baseLots = r.u64()
		r.skip(1)
		r.option()
		r.skip(16)
		r.option()
	case packetImmediateOrCancel:
		p.price, p.hasPrice = r.option()
		p.baseLots = r.u64()
		p.quoteLots, p.hasQuoteLots = r.option()
		p.minBaseLots, p.minQuoteLots = r.u64(), r.u64()
		r.skip(1)
		r.option()
		r.skip(16)
		r.option()
	default:
		r.fail(errors.New("order packet kind unknown"))
	}
	flags := r.u8()
	r.skip(1)
	p.reduceOnly = flags == orderFlagReduceOnly
	switch {
	case p.side != sideBid && p.side != sideAsk:
		r.fail(errors.New("order packet side invalid"))
	case flags != 0 && !p.reduceOnly:
		r.fail(errors.New("order packet flags invalid"))
	}
	return p
}

// triggerLegs reads the greater and less Option<TriggerOrderParams> of a conditional order, in that order.
func (r *packetReader) triggerLegs() []triggerOrder {
	var legs []triggerOrder
	for _, slot := range []byte{triggerGreater, triggerLess} {
		if r.tag() {
			legs = append(legs, triggerOrder{slot: slot, direction: r.u8(), side: r.u8(), kind: r.u8(), triggerTicks: r.u64(), executionTicks: r.u64()})
		}
	}
	return legs
}

// fail records err unless an earlier failure is already recorded.
func (r *packetReader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

// finish returns the first failure, or an error naming what was read if any bytes are left over.
func (r *packetReader) finish(what string) error {
	if r.err != nil {
		return r.err
	}
	if len(r.b) != 0 {
		return errors.New(what + " has trailing bytes")
	}
	return nil
}

// decodeOrderPacket reads the packet that follows the 8-byte tag of a place order instruction.
func decodeOrderPacket(data []byte) (orderPacket, error) {
	r := &packetReader{b: data}
	p := r.orderPacket()
	if err := r.finish("order packet"); err != nil {
		return orderPacket{}, err
	}
	return p, nil
}

// decodeLimitWithConditionals reads the data after the 8-byte tag of a place_limit_order_with_conditionals: the order
// packet, the slot and the greater and less trigger legs, at least one of which must be set.
func decodeLimitWithConditionals(data []byte) (orderPacket, []triggerOrder, error) {
	r := &packetReader{b: data}
	p := r.orderPacket()
	r.skip(slotLen)
	legs := r.triggerLegs()
	if err := r.finish("limit order with conditionals"); err != nil {
		return orderPacket{}, nil, err
	}
	if len(legs) == 0 {
		return orderPacket{}, nil, errors.New("limit order with conditionals has no trigger")
	}
	return p, legs, nil
}

// decodeConditional reads the data after the 8-byte tag of a place_attached_conditional_order (attached set) or a
// place_position_conditional_order: an attached one's FifoOrderId, the asset id, the greater and less trigger legs and a
// position one's size in lots or percent.
func decodeConditional(data []byte, attached bool) (conditionalOrder, error) {
	r := &packetReader{b: data}
	var c conditionalOrder
	if attached {
		r.skip(fifoOrderIDLen)
	}
	r.skip(assetIDLen)
	c.triggers = r.triggerLegs()
	if !attached {
		if r.tag() {
			c.sizeLots, c.hasSizeLots = r.u64(), true
		}
		if r.tag() {
			c.sizePercent, c.hasSizePercent = r.u8(), true
		}
	}
	if err := r.finish("conditional order"); err != nil {
		return conditionalOrder{}, err
	}
	if len(c.triggers) == 0 {
		return conditionalOrder{}, errors.New("conditional order has no trigger")
	}
	return c, nil
}
