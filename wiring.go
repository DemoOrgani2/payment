package payment

import (
	"net/http"
	"os"

	"github.com/go-kit/kit/log"
	"golang.org/x/net/context"

	stdopentracing "github.com/opentracing/opentracing-go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/weaveworks/common/middleware"
)

var (
	HTTPLatency = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "Time (in seconds) spent serving HTTP requests.",
		Buckets: prometheus.DefBuckets,
	}, []string{"method", "path", "status_code", "isWS"})
)

func init() {
	prometheus.MustRegister(HTTPLatency)
}

// WireUp builds the service with records in memory. /paymentRefund takes its token from PAYMENT_REFUND_TOKEN
// (unset: refunds are off).
func WireUp(ctx context.Context, declineAmount float32, tracer stdopentracing.Tracer, serviceName string) (http.Handler, log.Logger) {
	return WireUpWithRefunds(ctx, declineAmount, os.Getenv("PAYMENT_REFUND_TOKEN"), NewMemoryStore(), tracer, serviceName)
}

func WireUpWithRefunds(ctx context.Context, declineAmount float32, refundToken string, store *Store, tracer stdopentracing.Tracer, serviceName string) (http.Handler, log.Logger) {
	return WireUpWithCurrencies(ctx, declineAmount, Currencies{BaseCurrency: 1}, refundToken, store, tracer, serviceName)
}

// WireUpWithCurrencies builds the service accepting the given currencies (see ParseCurrencies).
func WireUpWithCurrencies(ctx context.Context, declineAmount float32, currencies Currencies, refundToken string, store *Store, tracer stdopentracing.Tracer, serviceName string) (http.Handler, log.Logger) {
	return WireUpWithSource(ctx, declineAmount, NewCurrencySource(currencies), refundToken, store, tracer, serviceName)
}

// WireUpWithSource builds the service with currencies that can change while it runs (see PollCurrencies).
func WireUpWithSource(ctx context.Context, declineAmount float32, currencies *CurrencySource, refundToken string, store *Store, tracer stdopentracing.Tracer, serviceName string) (http.Handler, log.Logger) {
	return WireUpWithOptions(ctx, declineAmount, currencies, store, HandlerOptions{RefundToken: refundToken}, tracer, serviceName)
}

// WireUpWithOptions builds the service with the given access rules (see HandlerOptions).
func WireUpWithOptions(ctx context.Context, declineAmount float32, currencies *CurrencySource, store *Store, opts HandlerOptions, tracer stdopentracing.Tracer, serviceName string) (http.Handler, log.Logger) {
	// Log domain.
	var logger log.Logger
	{
		logger = log.NewLogfmtLogger(os.Stderr)
		logger = log.NewContext(logger).With("ts", log.DefaultTimestampUTC)
		logger = log.NewContext(logger).With("caller", log.DefaultCaller)
	}

	// Service domain.
	var service Service
	{
		service = NewServiceWithSource(declineAmount, currencies, store)
		service = LoggingMiddleware(logger)(service)
	}

	// Endpoint domain.
	endpoints := MakeEndpoints(service, tracer)

	router := MakeHTTPHandlerWithOptions(ctx, endpoints, opts, logger, tracer)

	httpMiddleware := []middleware.Interface{
		middleware.Instrument{
			Duration:     HTTPLatency,
			RouteMatcher: router,
		},
	}

	// Handler
	handler := middleware.Merge(httpMiddleware...).Wrap(router)

	return handler, logger
}
