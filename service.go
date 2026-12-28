package payment

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Middleware decorates a service.
type Middleware func(Service) Service

type Service interface {
	Authorise(reference, currency string, total Money) (Authorisation, error) // POST /paymentAuth
	Refund(reference, currency string, amount Money) (Refund, error)          // POST /paymentRefund
	// RefundWithKey pays back part of a charge under its own key (e.g. one per returned parcel): a charge may have
	// several such refunds, each paid at most once, together never more than was charged.
	RefundWithKey(reference, key, currency string, amount Money) (Refund, error)
	Health() []Health // GET /health
}

// Refund pays back (part of) a charge. Reference names the charge, as given when it was authorised. A charge is
// refunded at most once: asking again with the same reference and amount returns the first refund and pays nothing
// more, so a caller that got no answer can safely ask again. Refunds are recorded durably (see Store) before they are
// reported.
type Refund struct {
	Refunded  bool   `json:"refunded"`
	Message   string `json:"message"`
	ID        string `json:"id,omitempty"`
	Reference string `json:"reference"`
	// Key names this refund, when it is not the charge's only one (partial refunds); empty: keyed by Reference.
	Key      string    `json:"key,omitempty"`
	Amount   Money     `json:"amount"`
	Currency string    `json:"currency"`
	At       time.Time `json:"at,omitempty"`
}

type Authorisation struct {
	Authorised bool   `json:"authorised"`
	Message    string `json:"message"`
}

type Health struct {
	Service string `json:"service"`
	Status  string `json:"status"`
	Time    string `json:"time"`
}

// NewAuthorisationService returns the demo payment service, in USD only, with records kept in memory only.
func NewAuthorisationService(declineOverAmount float32) Service {
	return NewService(declineOverAmount, NewMemoryStore())
}

// NewService returns the demo payment service in USD only: see NewServiceWithCurrencies.
func NewService(declineOverAmount float32, store *Store) Service {
	return NewServiceWithCurrencies(declineOverAmount, Currencies{BaseCurrency: 1}, store)
}

// NewServiceWithCurrencies returns the demo payment service: it authorises any amount up to declineOverAmount US
// dollars (in another currency, that limit converted at its rate), and keeps the charges named with a reference,
// and their refunds, in store.
func NewServiceWithCurrencies(declineOverAmount float32, currencies Currencies, store *Store) Service {
	return NewServiceWithSource(declineOverAmount, NewCurrencySource(currencies), store)
}

// NewServiceWithSource is NewServiceWithCurrencies with currencies that can change while it runs.
func NewServiceWithSource(declineOverAmount float32, currencies *CurrencySource, store *Store) Service {
	return &service{declineOverAmount: declineOverAmount, currencies: currencies, store: store}
}

type service struct {
	declineOverAmount float32
	currencies        *CurrencySource
	store             *Store
}

// currency checks a requested currency (empty means USD, for callers from before currencies) and returns it with
// its rate, read once.
func (s *service) currency(code string) (string, float64, error) {
	if code == "" {
		code = BaseCurrency
	}
	rate, ok := s.currencies.Get()[code]
	if !ok {
		return "", 0, ErrUnsupportedCurrency
	}
	return code, rate, nil
}

// chargeCurrency is a recorded charge's currency: charges recorded before currencies were in USD.
func chargeCurrency(c Charge) string {
	if c.Currency == "" {
		return BaseCurrency
	}
	return c.Currency
}

// MaxReference is the longest charge reference accepted.
const MaxReference = 64

func validReference(reference string) bool {
	return reference != "" && len(reference) <= MaxReference && strings.TrimSpace(reference) == reference
}

// Authorise charges amount. With a reference the charge is recorded (durably, before it is reported) so it can be
// refunded later; authorising the same reference again returns the recorded result and charges nothing more.
func (s *service) Authorise(reference, currency string, amount Money) (Authorisation, error) {
	if amount <= 0 {
		return Authorisation{}, ErrInvalidPaymentAmount
	}
	if reference != "" && !validReference(reference) {
		return Authorisation{}, ErrInvalidReference
	}
	currency, rate, err := s.currency(currency)
	if err != nil {
		return Authorisation{}, err
	}
	if reference != "" {
		s.store.mu.Lock()
		defer s.store.mu.Unlock()
		// The same charge asked for again: the recorded answer, nothing charged twice.
		if previous, ok := s.store.charges[reference]; ok {
			if previous.Amount != amount || chargeCurrency(previous) != currency {
				return Authorisation{}, ErrReferenceConflict
			}
			return Authorisation{Authorised: true, Message: "Payment authorised"}, nil
		}
	}
	// The limit, in this currency's cents (a limit, so float arithmetic is fine here; amounts stay exact).
	if limit := Money(math.Round(float64(s.declineOverAmount) * 100 * rate)); amount > limit {
		message := "Payment declined: amount exceeds " + limit.String()
		if currency != BaseCurrency {
			message += " " + currency
		}
		return Authorisation{Authorised: false, Message: message}, nil
	}
	if reference != "" {
		charge := Charge{Reference: reference, Amount: amount, Currency: currency, At: time.Now().UTC()}
		if err := s.store.append(record{Charge: &charge}); err != nil {
			return Authorisation{}, ErrStoreUnavailable
		}
		s.store.charges[reference] = charge
	}
	return Authorisation{Authorised: true, Message: "Payment authorised"}, nil
}

func (s *service) Refund(reference, currency string, amount Money) (Refund, error) {
	return s.RefundWithKey(reference, "", currency, amount)
}

func (s *service) RefundWithKey(reference, key, currency string, amount Money) (Refund, error) {
	if !validReference(reference) {
		return Refund{}, ErrInvalidReference
	}
	if key != "" && !validReference(key) {
		return Refund{}, ErrInvalidReference
	}
	if amount <= 0 {
		return Refund{}, ErrInvalidPaymentAmount
	}
	// A refund goes back in the charge's own currency, whether or not that currency is still offered for new
	// charges: withdrawing a currency must not strand refunds of what was paid in it.
	if currency == "" {
		currency = BaseCurrency
	}
	if !supportedCurrencies[currency] {
		return Refund{}, ErrUnsupportedCurrency
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	storeKey := refundKey(reference, key)
	if previous, ok := s.store.refunds[storeKey]; ok {
		if previous.Reference != reference || previous.Amount != amount || refundCurrency(previous) != currency {
			return Refund{}, ErrReferenceConflict
		}
		return previous, nil
	}
	charge, ok := s.store.charges[reference]
	if !ok {
		return Refund{}, ErrUnknownCharge
	}
	if chargeCurrency(charge) != currency {
		// A refund is paid in the currency of the charge, never converted.
		return Refund{}, ErrCurrencyMismatch
	}
	// All refunds of this charge together (partial refunds under other keys included) never exceed it.
	if amount > charge.Amount-s.store.refundedFor(reference) {
		return Refund{}, ErrRefundExceedsCharge
	}
	refund := Refund{
		Refunded:  true,
		Message:   "Refund issued",
		ID:        fmt.Sprintf("rf-%d", time.Now().UnixNano()),
		Reference: reference,
		Key:       key,
		Amount:    amount,
		Currency:  currency,
		At:        time.Now().UTC(),
	}
	// Recorded before it is reported: after a restart the same request finds it and pays nothing more.
	if err := s.store.append(record{Refund: &refund}); err != nil {
		return Refund{}, ErrStoreUnavailable
	}
	s.store.addRefund(refund)
	return refund, nil
}

// refundKey is where a refund is kept: under its own key, or (the charge's only refund) under the charge's reference.
// Keys and references share one namespace; a key equal to another charge's reference is refused by the Reference
// check above, as its recorded refund names that other charge.
func refundKey(reference, key string) string {
	if key == "" {
		return reference
	}
	return "key:" + key
}

func (s *service) Health() []Health {
	var health []Health
	app := Health{"payment", "OK", time.Now().String()}
	health = append(health, app)
	return health
}

var ErrInvalidPaymentAmount = errors.New("Invalid payment amount")
var ErrInvalidReference = errors.New("Invalid payment reference")
var ErrReferenceConflict = errors.New("This reference was already used for a different amount")
var ErrUnknownCharge = errors.New("No charge with this reference")
var ErrRefundExceedsCharge = errors.New("Refund exceeds the amount charged")
var ErrStoreUnavailable = errors.New("Payment records unavailable")
var ErrUnsupportedCurrency = errors.New("Currency not supported")
var ErrCurrencyMismatch = errors.New("Refund currency differs from the charge's currency")

// refundCurrency is a recorded refund's currency: refunds recorded before currencies were in USD.
func refundCurrency(r Refund) string {
	if r.Currency == "" {
		return BaseCurrency
	}
	return r.Currency
}
