package payment

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BaseCurrency is the currency the payment limit (-decline) is given in.
const BaseCurrency = "USD"

// Currencies maps each accepted currency to its rate: units per US dollar (USD is 1).
type Currencies map[string]float64

var supportedCurrencies = map[string]bool{"USD": true, "EUR": true, "GBP": true, "INR": true}

// ParseCurrencies reads CURRENCY_RATES, e.g. "EUR=0.92,GBP=0.79,INR=83.50" (the same value orders has). USD is
// always accepted.
func ParseCurrencies(spec string) (Currencies, error) {
	c := Currencies{BaseCurrency: 1}
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, "=")
		if len(parts) != 2 {
			return nil, fmt.Errorf("CURRENCY_RATES: expected CODE=rate, got %q", entry)
		}
		code := strings.ToUpper(strings.TrimSpace(parts[0]))
		if !supportedCurrencies[code] || code == BaseCurrency {
			return nil, fmt.Errorf("CURRENCY_RATES: unsupported currency %q", code)
		}
		rate, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if err != nil || rate <= 0 || rate >= 1000000 {
			return nil, fmt.Errorf("CURRENCY_RATES: bad rate for %s: %q", code, parts[1])
		}
		c[code] = rate
	}
	return c, nil
}

// CurrencySource holds the currencies in force, which can change while the service runs (FetchCurrencies).
type CurrencySource struct {
	mu         sync.RWMutex
	currencies Currencies
}

// NewCurrencySource starts with the given currencies.
func NewCurrencySource(c Currencies) *CurrencySource {
	return &CurrencySource{currencies: c}
}

// Get returns the currencies in force (do not modify).
func (s *CurrencySource) Get() Currencies {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.currencies
}

// Set replaces the currencies in force; it reports whether they changed.
func (s *CurrencySource) Set(c Currencies) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := !reflect.DeepEqual(s.currencies, c)
	s.currencies = c
	return changed
}

// FetchCurrencies reads the currencies orders prices in from its GET /currencies, so that payment's limits use the
// same rates as the orders it is asked to charge.
func FetchCurrencies(client *http.Client, url string) (Currencies, error) {
	res, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", url, res.StatusCode)
	}
	var body struct {
		Base       string `json:"base"`
		Currencies []struct {
			Code string `json:"code"`
			Rate string `json:"rate"`
		} `json:"currencies"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64*1024)).Decode(&body); err != nil {
		return nil, err
	}
	if body.Base != BaseCurrency {
		return nil, fmt.Errorf("%s: unexpected base currency %q", url, body.Base)
	}
	var spec []string
	for _, c := range body.Currencies {
		if c.Code != BaseCurrency {
			spec = append(spec, c.Code+"="+c.Rate)
		}
	}
	return ParseCurrencies(strings.Join(spec, ","))
}

// PollCurrencies keeps source up to date from url every interval (first at once). On failure the last known
// currencies stay in force.
func PollCurrencies(source *CurrencySource, url string, interval time.Duration, logf func(...interface{})) {
	client := &http.Client{Timeout: 5 * time.Second}
	for {
		c, err := FetchCurrencies(client, url)
		if err != nil {
			logf("currencies", "not updated", "err", err)
		} else if source.Set(c) {
			logf("currencies", "updated", "rates", fmt.Sprint(c))
		}
		time.Sleep(interval)
	}
}
