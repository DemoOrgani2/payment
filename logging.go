package payment

import (
	"github.com/go-kit/kit/log"
	"time"
)

// LoggingMiddleware logs method calls, parameters, results, and elapsed time.
func LoggingMiddleware(logger log.Logger) Middleware {
	return func(next Service) Service {
		return loggingMiddleware{
			next:   next,
			logger: logger,
		}
	}
}

type loggingMiddleware struct {
	next   Service
	logger log.Logger
}

func (mw loggingMiddleware) Authorise(reference, currency string, amount Money) (auth Authorisation, err error) {
	defer func(begin time.Time) {
		mw.logger.Log(
			"method", "Authorise",
			"result", auth.Authorised,
			"took", time.Since(begin),
		)
	}(time.Now())
	return mw.next.Authorise(reference, currency, amount)
}

func (mw loggingMiddleware) Refund(reference, currency string, amount Money) (refund Refund, err error) {
	defer func(begin time.Time) {
		mw.logger.Log(
			"method", "Refund",
			"reference", reference,
			"amount", amount.String(),
			"currency", currency,
			"result", refund.Refunded,
			"err", err,
			"took", time.Since(begin),
		)
	}(time.Now())
	return mw.next.Refund(reference, currency, amount)
}

func (mw loggingMiddleware) RefundWithKey(reference, key, currency string, amount Money) (refund Refund, err error) {
	defer func(begin time.Time) {
		mw.logger.Log(
			"method", "RefundWithKey",
			"reference", reference,
			"key", key,
			"amount", amount.String(),
			"currency", currency,
			"result", refund.Refunded,
			"err", err,
			"took", time.Since(begin),
		)
	}(time.Now())
	return mw.next.RefundWithKey(reference, key, currency, amount)
}

func (mw loggingMiddleware) Health() (health []Health) {
	defer func(begin time.Time) {
		mw.logger.Log(
			"method", "Health",
			"result", len(health),
			"took", time.Since(begin),
		)
	}(time.Now())
	return mw.next.Health()
}
