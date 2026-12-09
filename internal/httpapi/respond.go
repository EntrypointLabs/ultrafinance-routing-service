package httpapi

import (
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Error codes returned to callers, the message shown when an order's outcome is unknown, and the seconds a caller waits when a venue rate limits us.
const (
	CodeRejected              = venue.CodeRejected
	CodeUnsupported           = "unsupported"
	CodeNotConfigured         = "not_configured"
	CodeUpstream              = "upstream_error"
	CodeMarketDataUnavailable = "market_data_unavailable"
	unconfirmedMessage        = "order submitted but outcome unknown; reconcile by querying orders before retrying"
	venueRetryAfter           = "5"
)

// LegError describes why one part of a multi-order request failed.
type LegError struct {
	Status int            `json:"status"`
	Error  httperror.Body `json:"error"`
}

// PartialResponse is the reply when some orders in a request worked and others failed.
type PartialResponse struct {
	Results   []venue.OrderResult `json:"results"`
	Errors    []LegError          `json:"errors"`
	RequestID string              `json:"requestId,omitempty"`
}

// StatusCode tells the API to reply with a multi-status code for partial results.
func (PartialResponse) StatusCode() int { return http.StatusMultiStatus }

// NewErrorMapper sets up which HTTP status and error code each known error turns into.
func NewErrorMapper() *httperror.Mapper {
	m := httperror.NewMapper()
	m.Register(auth.ErrUnauthenticated, http.StatusUnauthorized, httperror.CodeUnauthorized)
	m.Register(auth.ErrForbidden, http.StatusForbidden, httperror.CodeForbidden)
	m.Register(venue.ErrUnconfirmed, http.StatusAccepted, middleware.CodeOutcomeUnknown)
	m.Register(venue.ErrRejected, http.StatusUnprocessableEntity, CodeRejected)
	m.Register(venue.ErrNotFound, http.StatusNotFound, httperror.CodeNotFound)
	m.Register(venue.ErrInvalidOrder, http.StatusBadRequest, httperror.CodeBadRequest)
	m.Register(venue.ErrUnsupported, http.StatusNotImplemented, CodeUnsupported)
	m.Register(venue.ErrNotConfigured, http.StatusServiceUnavailable, CodeNotConfigured)
	m.Register(signer.ErrNotConfigured, http.StatusServiceUnavailable, CodeNotConfigured)
	m.Register(venue.ErrRateLimited, http.StatusTooManyRequests, middleware.CodeRateLimited)
	m.Register(venue.ErrUpstream, http.StatusBadGateway, CodeUpstream)
	return m
}
