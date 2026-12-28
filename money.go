package payment

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Money is an amount in whole cents (minor units). It is read from and written to JSON as a plain decimal number
// ("12.50") without passing through a float, so amounts stay exact however large.
type Money int64

var moneyPattern = regexp.MustCompile(`^(\d{1,13})(?:\.(\d{1,2}))?$`)

// ParseMoney reads "12", "12.5" or "12.50" (at most 2 decimals, not negative).
func ParseMoney(s string) (Money, error) {
	m := moneyPattern.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid amount %q", s)
	}
	whole, _ := strconv.ParseInt(m[1], 10, 64)
	cents, _ := strconv.ParseInt((m[2] + "00")[:2], 10, 64)
	return Money(whole*100 + cents), nil
}

// MustMoney is ParseMoney for constants (tests).
func MustMoney(s string) Money {
	m, err := ParseMoney(s)
	if err != nil {
		panic(err)
	}
	return m
}

func (m Money) String() string {
	return fmt.Sprintf("%d.%02d", int64(m)/100, int64(m)%100)
}

func (m Money) MarshalJSON() ([]byte, error) {
	return []byte(m.String()), nil
}

// UnmarshalJSON takes a JSON number (or a string holding one) as written, e.g. 200000.07.
func (m *Money) UnmarshalJSON(b []byte) error {
	v, err := ParseMoney(strings.Trim(string(b), `"`))
	if err != nil {
		return err
	}
	*m = v
	return nil
}
