package payment

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"net/http"

	"github.com/go-kit/kit/log"
	"github.com/go-kit/kit/circuitbreaker"
	"github.com/go-kit/kit/tracing/opentracing"
	httptransport "github.com/go-kit/kit/transport/http"
	"github.com/gorilla/mux"
	stdopentracing "github.com/opentracing/opentracing-go"
	"github.com/prometheus/client_golang/prometheus/promhttp"
        "github.com/streadway/handy/breaker"
	"golang.org/x/net/context"
)

// MakeHTTPHandler mounts the endpoints into a REST-y HTTP handler.
func MakeHTTPHandler(ctx context.Context, e Endpoints, logger log.Logger, tracer stdopentracing.Tracer) *mux.Router {
	return MakeHTTPHandlerWithRefunds(ctx, e, "", logger, tracer)
}

// RefundTokenHeader carries the token that /paymentRefund requires.
const RefundTokenHeader = "X-Refund-Token"

// MakeHTTPHandlerWithRefunds is MakeHTTPHandler with /paymentRefund accepting requests that carry refundToken in
// the X-Refund-Token header. An empty refundToken turns refunds off (503): money must not leave on anyone's say-so.
func MakeHTTPHandlerWithRefunds(ctx context.Context, e Endpoints, refundToken string, logger log.Logger, tracer stdopentracing.Tracer) *mux.Router {
	return MakeHTTPHandlerWithOptions(ctx, e, HandlerOptions{RefundToken: refundToken}, logger, tracer)
}

// PaymentTokenHeader carries the token that /paymentAuth requires when HandlerOptions.RequirePaymentToken is set.
const PaymentTokenHeader = "X-Payment-Token"

// HandlerOptions: who may refund (RefundToken; empty turns refunds off), and who may charge. With
// RequirePaymentToken, /paymentAuth only accepts requests carrying PaymentToken (empty: no charge is accepted,
// 503), so nothing but orders can create charge records. Without it /paymentAuth is open, as upstream.
type HandlerOptions struct {
	RefundToken         string
	PaymentToken        string
	RequirePaymentToken bool
}

// MakeHTTPHandlerWithOptions mounts the endpoints with the given access rules.
func MakeHTTPHandlerWithOptions(ctx context.Context, e Endpoints, opts HandlerOptions, logger log.Logger, tracer stdopentracing.Tracer) *mux.Router {
	refundToken := opts.RefundToken
	r := mux.NewRouter().StrictSlash(false)
	options := []httptransport.ServerOption{
		httptransport.ServerErrorLogger(logger),
		httptransport.ServerErrorEncoder(encodeError),
	}

	r.Methods("POST").Path("/paymentAuth").Handler(httptransport.NewServer(
		ctx,
		circuitbreaker.HandyBreaker(breaker.NewBreaker(0.2))(e.AuthoriseEndpoint),
		authorised(opts, decodeAuthoriseRequest),
		encodeAuthoriseResponse,
		append(options, httptransport.ServerBefore(opentracing.FromHTTPRequest(tracer, "POST /paymentAuth", logger)))...,
	))
	r.Methods("POST").Path("/paymentRefund").Handler(httptransport.NewServer(
		ctx,
		e.RefundEndpoint,
		decodeRefundRequest(refundToken),
		encodeRefundResponse,
		append(options, httptransport.ServerBefore(opentracing.FromHTTPRequest(tracer, "POST /paymentRefund", logger)))...,
	))
	r.Methods("GET").Path("/health").Handler(httptransport.NewServer(
		ctx,
		circuitbreaker.HandyBreaker(breaker.NewBreaker(0.2))(e.HealthEndpoint),
		decodeHealthRequest,
		encodeHealthResponse,
		append(options, httptransport.ServerBefore(opentracing.FromHTTPRequest(tracer, "GET /health", logger)))...,
	))
	r.Handle("/metrics", promhttp.Handler())
	return r
}

func encodeError(_ context.Context, err error, w http.ResponseWriter) {
	code := http.StatusInternalServerError
	switch err {
	case ErrRefundsDisabled, ErrPaymentsDisabled:
		code = http.StatusServiceUnavailable
	case ErrRefundForbidden, ErrPaymentForbidden:
		code = http.StatusForbidden
	case ErrReferenceConflict:
		code = http.StatusConflict
	case ErrUnknownCharge:
		code = http.StatusNotFound
	case ErrRefundExceedsCharge, ErrCurrencyMismatch:
		code = http.StatusUnprocessableEntity
	case ErrUnsupportedCurrency:
		code = http.StatusBadRequest
	case ErrInvalidReference, ErrInvalidRefundRequest:
		code = http.StatusBadRequest
	case ErrStoreUnavailable:
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"error":       err.Error(),
		"status_code": code,
		"status_text": http.StatusText(code),
	})
}

// authorised checks the payment token (when required) before decoding a charge request.
func authorised(opts HandlerOptions, next httptransport.DecodeRequestFunc) httptransport.DecodeRequestFunc {
	return func(ctx context.Context, r *http.Request) (interface{}, error) {
		if opts.RequirePaymentToken {
			if opts.PaymentToken == "" {
				return nil, ErrPaymentsDisabled
			}
			if subtle.ConstantTimeCompare([]byte(r.Header.Get(PaymentTokenHeader)), []byte(opts.PaymentToken)) != 1 {
				return nil, ErrPaymentForbidden
			}
		}
		return next(ctx, r)
	}
}

var ErrPaymentsDisabled = errors.New("Payments are not enabled")
var ErrPaymentForbidden = errors.New("Payment not allowed")

func decodeAuthoriseRequest(_ context.Context, r *http.Request) (interface{}, error) {
	// Read the content (a charge request is small: anything bigger is refused)
	var bodyBytes []byte
	if r.Body != nil {
		var err error
		bodyBytes, err = ioutil.ReadAll(http.MaxBytesReader(nil, r.Body, 16384))
		if err != nil {
			return nil, err
		}
	}
	// Save the content
	bodyString := string(bodyBytes)

	// Decode auth request
	var request AuthoriseRequest
	if err := json.Unmarshal(bodyBytes, &request); err != nil {
		return nil, err
	}

	// If amount isn't present, error
	if request.Amount == 0 {
		return nil, &UnmarshalKeyError{
			Key:  "amount",
			JSON: bodyString,
		}
	}
	return request, nil
}

type UnmarshalKeyError struct {
	Key  string
	JSON string
}

func (e *UnmarshalKeyError) Error() string {
	return fmt.Sprintf("Cannot unmarshal object key %q from JSON: %s", e.Key, e.JSON)
}

var ErrInvalidJson = errors.New("Invalid json")

func encodeAuthoriseResponse(ctx context.Context, w http.ResponseWriter, response interface{}) error {
	resp := response.(AuthoriseResponse)
	if resp.Err != nil {
		encodeError(ctx, resp.Err, w)
		return nil
	}
	return encodeResponse(ctx, w, resp.Authorisation)
}

var ErrRefundsDisabled = errors.New("Refunds are not enabled")
var ErrRefundForbidden = errors.New("Refund not allowed")
var ErrInvalidRefundRequest = errors.New("Invalid refund request")

func decodeRefundRequest(token string) httptransport.DecodeRequestFunc {
	return func(_ context.Context, r *http.Request) (interface{}, error) {
		if token == "" {
			return nil, ErrRefundsDisabled
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(RefundTokenHeader)), []byte(token)) != 1 {
			return nil, ErrRefundForbidden
		}
		var request RefundRequest
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4096)).Decode(&request); err != nil {
			return nil, ErrInvalidRefundRequest
		}
		return request, nil
	}
}

func encodeRefundResponse(ctx context.Context, w http.ResponseWriter, response interface{}) error {
	resp := response.(RefundResponse)
	if resp.Err != nil {
		encodeError(ctx, resp.Err, w)
		return nil
	}
	return encodeResponse(ctx, w, resp.Refund)
}

func decodeHealthRequest(_ context.Context, r *http.Request) (interface{}, error) {
	return struct{}{}, nil
}

func encodeHealthResponse(ctx context.Context, w http.ResponseWriter, response interface{}) error {
	return encodeResponse(ctx, w, response.(healthResponse))
}

func encodeResponse(_ context.Context, w http.ResponseWriter, response interface{}) error {
	// All of our response objects are JSON serializable, so we just do that.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(response)
}
