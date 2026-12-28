package payment

import (
	"github.com/go-kit/kit/endpoint"
	"github.com/go-kit/kit/tracing/opentracing"
	stdopentracing "github.com/opentracing/opentracing-go"
	"golang.org/x/net/context"
)

// Endpoints collects the endpoints that comprise the Service.
type Endpoints struct {
	AuthoriseEndpoint endpoint.Endpoint
	RefundEndpoint    endpoint.Endpoint
	HealthEndpoint    endpoint.Endpoint
}

// MakeEndpoints returns an Endpoints structure, where each endpoint is
// backed by the given service.
func MakeEndpoints(s Service, tracer stdopentracing.Tracer) Endpoints {
	return Endpoints{
		AuthoriseEndpoint: opentracing.TraceServer(tracer, "POST /paymentAuth")(MakeAuthoriseEndpoint(s)),
		RefundEndpoint:    opentracing.TraceServer(tracer, "POST /paymentRefund")(MakeRefundEndpoint(s)),
		HealthEndpoint:    opentracing.TraceServer(tracer, "GET /health")(MakeHealthEndpoint(s)),
	}
}

// MakeListEndpoint returns an endpoint via the given service.
func MakeAuthoriseEndpoint(s Service) endpoint.Endpoint {
	return func(ctx context.Context, request interface{}) (response interface{}, err error) {
		var span stdopentracing.Span
		span, ctx = stdopentracing.StartSpanFromContext(ctx, "authorize payment")
		span.SetTag("service", "payment")
		defer span.Finish()
		req := request.(AuthoriseRequest)
		authorisation, err := s.Authorise(req.Reference, req.Currency, req.Amount)
		return AuthoriseResponse{Authorisation: authorisation, Err: err}, nil
	}
}

// MakeRefundEndpoint returns an endpoint that refunds via the given service.
func MakeRefundEndpoint(s Service) endpoint.Endpoint {
	return func(ctx context.Context, request interface{}) (response interface{}, err error) {
		var span stdopentracing.Span
		span, ctx = stdopentracing.StartSpanFromContext(ctx, "refund payment")
		span.SetTag("service", "payment")
		defer span.Finish()
		req := request.(RefundRequest)
		refund, err := s.RefundWithKey(req.Reference, req.Key, req.Currency, req.Amount)
		return RefundResponse{Refund: refund, Err: err}, nil
	}
}

// RefundRequest asks for Amount of the charge named Reference to be paid back.
type RefundRequest struct {
	Reference string `json:"reference"`
	Amount    Money  `json:"amount"`
	// Currency must be the charge's; USD if absent.
	Currency string `json:"currency,omitempty"`
	// Key, optional: names this refund when a charge is refunded in parts (e.g. "return-<id>"). Each key is paid
	// once; without one the charge's single refund is meant, as before.
	Key string `json:"key,omitempty"`
}

// RefundResponse returns the Refund, or an error, Err.
type RefundResponse struct {
	Refund Refund
	Err    error
}

// MakeHealthEndpoint returns current health of the given service.
func MakeHealthEndpoint(s Service) endpoint.Endpoint {
	return func(ctx context.Context, request interface{}) (response interface{}, err error) {
		var span stdopentracing.Span
		span, ctx = stdopentracing.StartSpanFromContext(ctx, "health check")
		span.SetTag("service", "payment")
		defer span.Finish()
		health := s.Health()
		return healthResponse{Health: health}, nil
	}
}

// AuthoriseRequest represents a request for payment authorisation.
// The Amount is the total amount of the transaction
type AuthoriseRequest struct {
	Amount Money `json:"amount"`
	// Reference, optional, names the charge so it can be refunded later (orders sends one per order).
	Reference string `json:"reference,omitempty"`
	// Currency of Amount (USD, EUR, GBP or INR, as configured); USD if absent.
	Currency string `json:"currency,omitempty"`
}

// AuthoriseResponse returns a response of type Authorisation and an error, Err.
type AuthoriseResponse struct {
	Authorisation Authorisation
	Err           error
}

type healthRequest struct {
	//
}

type healthResponse struct {
	Health []Health `json:"health"`
}
