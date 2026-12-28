package payment

import (
	"bytes"
	"encoding/json"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opentracing/opentracing-go"
	"golang.org/x/net/context"
)

func charged(t *testing.T, s Service, ref string, amount Money) {
	a, err := s.Authorise(ref, "", amount)
	if err != nil || !a.Authorised {
		t.Fatalf("authorise %s: %+v %v", ref, a, err)
	}
}

func TestRefundOnlyARecordedChargeAndOnlyOnce(t *testing.T) {
	s := NewAuthorisationService(100)
	if _, err := s.Refund("order-1", "", MustMoney("5")); err != ErrUnknownCharge {
		t.Fatalf("refund of an unknown charge: want ErrUnknownCharge, got %v", err)
	}
	charged(t, s, "order-1", MustMoney("12.5"))
	if _, err := s.Refund("order-1", "", MustMoney("13")); err != ErrRefundExceedsCharge {
		t.Fatalf("refund above the charge: want ErrRefundExceedsCharge, got %v", err)
	}
	first, err := s.Refund("order-1", "", MustMoney("12.5"))
	if err != nil || !first.Refunded || first.ID == "" {
		t.Fatalf("expected refund, got %+v %v", first, err)
	}
	again, err := s.Refund("order-1", "", MustMoney("12.5"))
	if err != nil || again != first {
		t.Fatalf("repeat should return the first refund, got %+v %v", again, err)
	}
	if _, err := s.Refund("order-1", "", MustMoney("10")); err != ErrReferenceConflict {
		t.Fatalf("different amount for the same charge: want ErrReferenceConflict, got %v", err)
	}
}

func TestAuthoriseWithAReferenceIsRecordedOnce(t *testing.T) {
	s := NewAuthorisationService(100)
	charged(t, s, "order-2", MustMoney("20"))
	charged(t, s, "order-2", MustMoney("20")) // same request again: same answer, nothing more charged
	if _, err := s.Authorise("order-2", "", MustMoney("30")); err != ErrReferenceConflict {
		t.Fatalf("reference reused for another amount: want ErrReferenceConflict, got %v", err)
	}
	if a, _ := s.Authorise("order-3", "", MustMoney("150")); a.Authorised {
		t.Fatal("over the limit must be declined")
	}
	if _, err := s.Refund("order-3", "", MustMoney("1")); err != ErrUnknownCharge {
		t.Fatalf("a declined charge cannot be refunded: %v", err)
	}
}

func TestReferenceValidation(t *testing.T) {
	s := NewAuthorisationService(100)
	for _, ref := range []string{"", " x", strings.Repeat("a", MaxReference+1)} {
		if _, err := s.Refund(ref, "", MustMoney("1")); err != ErrInvalidReference {
			t.Errorf("refund reference %q: %v", ref, err)
		}
	}
	if _, err := s.Authorise(" x", "", MustMoney("1")); err != ErrInvalidReference {
		t.Errorf("authorise with a bad reference: %v", err)
	}
	if _, err := s.Refund("r", "", MustMoney("0")); err != ErrInvalidPaymentAmount {
		t.Errorf("zero amount: %v", err)
	}
}

func TestRefundIsNotPaidAgainAfterARestart(t *testing.T) {
	dir, _ := ioutil.TempDir("", "payment")
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "payments.log")
	now := time.Now().UTC()

	store, err := OpenStore(path, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(100, store)
	charged(t, s, "order-1", MustMoney("12.5"))
	first, _ := s.Refund("order-1", "", MustMoney("12.5"))
	store.Close()

	store, err = OpenStore(path, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	again, err := NewService(100, store).Refund("order-1", "", MustMoney("12.5"))
	if err != nil || again.ID != first.ID {
		t.Fatalf("after a restart the refund must be found, not paid again: %+v %v (first %s)", again, err, first.ID)
	}
}

func TestStoreSkipsATornLastLineAndDropsOldRecords(t *testing.T) {
	dir, _ := ioutil.TempDir("", "payment")
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "payments.log")
	now := time.Now().UTC()
	old, _ := json.Marshal(record{Charge: &Charge{Reference: "old", Amount: MustMoney("1"), At: now.Add(-48 * time.Hour)}})
	recent, _ := json.Marshal(record{Charge: &Charge{Reference: "new", Amount: MustMoney("2"), At: now}})
	ioutil.WriteFile(path, []byte(string(old)+"\n"+string(recent)+"\n{\"charge\":{\"refer"), 0600)

	store, err := OpenStore(path, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, ok := store.charges["old"]; ok {
		t.Error("a charge past the retention should be dropped")
	}
	if _, ok := store.charges["new"]; !ok {
		t.Error("a recent charge should be kept")
	}

	ioutil.WriteFile(path+"2", []byte("garbage\n"+string(recent)+"\n"), 0600)
	if _, err := OpenStore(path+"2", 24*time.Hour, now); err == nil {
		t.Error("damage before the last line must stop the service rather than lose records")
	}
}

func refundServer(token string) (*httptest.Server, Service) {
	store := NewMemoryStore()
	handler, _ := WireUpWithRefunds(context.Background(), 100, token, store, opentracing.GlobalTracer(), "test")
	return httptest.NewServer(handler), NewService(100, store)
}

func postRefund(t *testing.T, url, token, body string) (int, Refund) {
	req, _ := http.NewRequest("POST", url+"/paymentRefund", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(RefundTokenHeader, token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var r Refund
	json.NewDecoder(res.Body).Decode(&r)
	return res.StatusCode, r
}

func TestRefundHTTP(t *testing.T) {
	off, _ := refundServer("")
	defer off.Close()
	if code, _ := postRefund(t, off.URL, "x", `{"reference":"o1","amount":5}`); code != http.StatusServiceUnavailable {
		t.Errorf("no token configured: want 503, got %d", code)
	}

	ts, s := refundServer("secret")
	defer ts.Close()
	if code, _ := postRefund(t, ts.URL, "", `{"reference":"o1","amount":5}`); code != http.StatusForbidden {
		t.Errorf("missing token: want 403, got %d", code)
	}
	if code, _ := postRefund(t, ts.URL, "wrong", `{"reference":"o1","amount":5}`); code != http.StatusForbidden {
		t.Errorf("wrong token: want 403, got %d", code)
	}
	if code, _ := postRefund(t, ts.URL, "secret", `not json`); code != http.StatusBadRequest {
		t.Errorf("bad body: want 400, got %d", code)
	}
	if code, _ := postRefund(t, ts.URL, "secret", `{"reference":"o1","amount":5}`); code != http.StatusNotFound {
		t.Errorf("no such charge: want 404, got %d", code)
	}
	// Charged through the HTTP endpoint with a reference, as orders does.
	res, err := http.Post(ts.URL+"/paymentAuth", "application/json", bytes.NewBufferString(`{"amount":5,"reference":"o1"}`))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("authorise: %v %v", res, err)
	}
	res.Body.Close()
	if code, _ := postRefund(t, ts.URL, "secret", `{"reference":"o1","amount":6}`); code != http.StatusUnprocessableEntity {
		t.Errorf("more than charged: want 422, got %d", code)
	}
	code, r := postRefund(t, ts.URL, "secret", `{"reference":"o1","amount":5}`)
	if code != http.StatusOK || !r.Refunded || r.Reference != "o1" {
		t.Errorf("refund: got %d %+v", code, r)
	}
	if code, _ := postRefund(t, ts.URL, "secret", `{"reference":"o1","amount":4}`); code != http.StatusConflict {
		t.Errorf("conflicting repeat: want 409, got %d", code)
	}
	_ = s
}

func TestCurrencies(t *testing.T) {
	currencies, err := ParseCurrencies("EUR=0.92,GBP=0.79,INR=83.50")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"EUR", "JPY=150", "EUR=0", "EUR=x", "USD=2"} {
		if _, err := ParseCurrencies(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	s := NewServiceWithCurrencies(105, currencies, NewMemoryStore())

	// The limit is 105 USD converted: 8767.50 INR.
	if a, err := s.Authorise("inr-1", "INR", MustMoney("8767.5")); err != nil || !a.Authorised {
		t.Fatalf("INR within the converted limit: %+v %v", a, err)
	}
	if a, _ := s.Authorise("inr-2", "INR", MustMoney("8767.51")); a.Authorised || !strings.Contains(a.Message, "INR") {
		t.Errorf("INR over the converted limit must be declined: %+v", a)
	}
	if _, err := s.Authorise("jpy", "JPY", MustMoney("1")); err != ErrUnsupportedCurrency {
		t.Errorf("unsupported currency: %v", err)
	}
	// The same reference again in another currency is a conflict, not a second charge.
	if _, err := s.Authorise("inr-1", "EUR", MustMoney("8767.5")); err != ErrReferenceConflict {
		t.Errorf("same reference, other currency: %v", err)
	}

	charged := func(ref, ccy string, amount Money) {
		if a, err := s.Authorise(ref, ccy, amount); err != nil || !a.Authorised {
			t.Fatalf("authorise %s: %+v %v", ref, a, err)
		}
	}
	charged("eur-1", "EUR", MustMoney("11.27"))
	if _, err := s.Refund("eur-1", "USD", MustMoney("11.27")); err != ErrCurrencyMismatch {
		t.Errorf("refund in another currency: want ErrCurrencyMismatch, got %v", err)
	}
	if _, err := s.Refund("eur-1", "", MustMoney("11.27")); err != ErrCurrencyMismatch {
		t.Errorf("refund with no currency (USD) of a EUR charge: %v", err)
	}
	r, err := s.Refund("eur-1", "EUR", MustMoney("11.27"))
	if err != nil || !r.Refunded || r.Currency != "EUR" {
		t.Fatalf("EUR refund: %+v %v", r, err)
	}
	if again, _ := s.Refund("eur-1", "EUR", MustMoney("11.27")); again.ID != r.ID {
		t.Error("repeat must return the first refund")
	}
	if _, err := s.Refund("eur-1", "GBP", MustMoney("11.27")); err != ErrReferenceConflict {
		t.Errorf("repeat in another currency: %v", err)
	}
}

func TestChargesRecordedBeforeCurrenciesAreInUsd(t *testing.T) {
	store := NewMemoryStore()
	store.charges["old"] = Charge{Reference: "old", Amount: MustMoney("10"), At: time.Now()}
	s := NewServiceWithCurrencies(105, Currencies{"USD": 1, "EUR": 0.92}, store)
	if _, err := s.Refund("old", "EUR", MustMoney("10")); err != ErrCurrencyMismatch {
		t.Errorf("old charge refunded in EUR: %v", err)
	}
	if r, err := s.Refund("old", "USD", MustMoney("10")); err != nil || !r.Refunded {
		t.Errorf("old charge refunded in USD: %+v %v", r, err)
	}
}

func TestCurrenciesFollowOrders(t *testing.T) {
	body := `{"base":"USD","currencies":[{"code":"USD","rate":"1"},{"code":"EUR","rate":"0.92"},{"code":"INR","rate":"83.5"}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
	defer ts.Close()
	c, err := FetchCurrencies(http.DefaultClient, ts.URL)
	if err != nil || c["EUR"] != 0.92 || c["INR"] != 83.5 || c["USD"] != 1 || len(c) != 3 {
		t.Fatalf("fetched %v %v", c, err)
	}
	body = `{"base":"EUR","currencies":[]}`
	if _, err := FetchCurrencies(http.DefaultClient, ts.URL); err == nil {
		t.Error("accepted another base currency")
	}

	// A change takes effect for the next payment without a restart; removing a currency stops it being accepted.
	source := NewCurrencySource(Currencies{"USD": 1, "EUR": 0.92})
	s := NewServiceWithSource(105, source, NewMemoryStore())
	if a, _ := s.Authorise("", "EUR", MustMoney("96")); !a.Authorised {
		t.Fatal("96 EUR is within 105 USD at 0.92")
	}
	if !source.Set(Currencies{"USD": 1, "EUR": 0.5}) {
		t.Error("Set should report a change")
	}
	if a, _ := s.Authorise("", "EUR", MustMoney("96")); a.Authorised {
		t.Error("at 0.5, 96 EUR is over the limit")
	}
	source.Set(Currencies{"USD": 1})
	if _, err := s.Authorise("", "EUR", MustMoney("1")); err != ErrUnsupportedCurrency {
		t.Errorf("EUR removed: %v", err)
	}
}

func TestMoneyIsExact(t *testing.T) {
	for in, cents := range map[string]Money{"0.01": 1, "12": 1200, "12.5": 1250, "12.50": 1250, "200000.07": 20000007, "9999999999999.99": 999999999999999} {
		if m, err := ParseMoney(in); err != nil || m != cents {
			t.Errorf("%s: got %d %v, want %d", in, m, err, cents)
		}
	}
	for _, bad := range []string{"", "-1", "1.234", "1e5", "abc", "1.", ".5"} {
		if _, err := ParseMoney(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	var req AuthoriseRequest
	if err := json.Unmarshal([]byte(`{"amount":200000.07,"currency":"INR"}`), &req); err != nil || req.Amount != 20000007 {
		t.Errorf("large amount not exact: %d %v", req.Amount, err)
	}
	out, _ := json.Marshal(Refund{Amount: 20000007})
	if !strings.Contains(string(out), `"amount":200000.07`) {
		t.Errorf("written as %s", out)
	}
	// 200000.06 and 200000.07 stay different (as float32 they are the same number).
	s := NewServiceWithCurrencies(10000000, Currencies{"USD": 1}, NewMemoryStore())
	charged(t, s, "big", MustMoney("200000.07"))
	if _, err := s.Refund("big", "", MustMoney("200000.06")); err != nil {
		t.Errorf("a refund a cent below the charge: %v", err)
	}
	if _, err := s.Refund("big2", "", MustMoney("1")); err != ErrUnknownCharge {
		t.Errorf("%v", err)
	}
}

func TestRecordsWrittenAsFloatsStillRead(t *testing.T) {
	dir, _ := ioutil.TempDir("", "payment")
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "payments.log")
	ioutil.WriteFile(path, []byte(`{"charge":{"reference":"old","amount":12.98,"currency":"GBP","at":"`+time.Now().UTC().Format(time.RFC3339)+`"}}`+"\n"), 0600)
	store, err := OpenStore(path, 24*time.Hour, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if store.charges["old"].Amount != 1298 {
		t.Errorf("read %d cents", store.charges["old"].Amount)
	}
}

func TestRefundsSurviveACurrencyBeingWithdrawn(t *testing.T) {
	source := NewCurrencySource(Currencies{"USD": 1, "INR": 83.5})
	s := NewServiceWithSource(105, source, NewMemoryStore())
	charged := func(ref string) {
		if a, err := s.Authorise(ref, "INR", MustMoney("1084.67")); err != nil || !a.Authorised {
			t.Fatalf("%+v %v", a, err)
		}
	}
	charged("inr-order")
	source.Set(Currencies{"USD": 1}) // INR withdrawn
	if _, err := s.Authorise("new", "INR", MustMoney("10")); err != ErrUnsupportedCurrency {
		t.Errorf("new INR charges must be refused: %v", err)
	}
	if r, err := s.Refund("inr-order", "INR", MustMoney("1084.67")); err != nil || !r.Refunded {
		t.Errorf("refund of an INR charge after INR was withdrawn: %+v %v", r, err)
	}
	if _, err := s.Refund("inr-order", "JPY", MustMoney("1")); err != ErrUnsupportedCurrency {
		t.Errorf("JPY: %v", err)
	}
}

func TestChargesNeedThePaymentToken(t *testing.T) {
	post := func(url, token string) int {
		req, _ := http.NewRequest("POST", url+"/paymentAuth", bytes.NewBufferString(`{"amount":5,"reference":"r1"}`))
		if token != "" {
			req.Header.Set(PaymentTokenHeader, token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	serve := func(opts HandlerOptions) *httptest.Server {
		h, _ := WireUpWithOptions(context.Background(), 105, NewCurrencySource(Currencies{"USD": 1}), NewMemoryStore(), opts, opentracing.GlobalTracer(), "test")
		return httptest.NewServer(h)
	}
	off := serve(HandlerOptions{RequirePaymentToken: true})
	defer off.Close()
	if code := post(off.URL, "x"); code != http.StatusServiceUnavailable {
		t.Errorf("no token configured: want 503, got %d", code)
	}
	on := serve(HandlerOptions{RequirePaymentToken: true, PaymentToken: "pay"})
	defer on.Close()
	if code := post(on.URL, ""); code != http.StatusForbidden {
		t.Errorf("missing token: want 403, got %d", code)
	}
	if code := post(on.URL, "nope"); code != http.StatusForbidden {
		t.Errorf("wrong token: want 403, got %d", code)
	}
	if code := post(on.URL, "pay"); code != http.StatusOK {
		t.Errorf("right token: want 200, got %d", code)
	}
	big := bytes.NewBufferString(`{"amount":5,"reference":"` + strings.Repeat("a", 20000) + `"}`)
	req, _ := http.NewRequest("POST", on.URL+"/paymentAuth", big)
	req.Header.Set(PaymentTokenHeader, "pay")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode == http.StatusOK {
		t.Errorf("oversized body accepted: %v %v", res, err)
	}
}

func TestPartialRefundsUnderKeysNeverExceedTheCharge(t *testing.T) {
	s := NewAuthorisationService(100)
	charged(t, s, "order-p", MustMoney("30"))
	first, err := s.RefundWithKey("order-p", "return-1", "", MustMoney("10"))
	if err != nil || !first.Refunded || first.Key != "return-1" {
		t.Fatalf("first part: %+v %v", first, err)
	}
	again, err := s.RefundWithKey("order-p", "return-1", "", MustMoney("10"))
	if err != nil || again != first {
		t.Fatalf("same key again must return the first refund, got %+v %v", again, err)
	}
	if _, err := s.RefundWithKey("order-p", "return-1", "", MustMoney("5")); err != ErrReferenceConflict {
		t.Fatalf("same key, other amount: want ErrReferenceConflict, got %v", err)
	}
	if _, err := s.RefundWithKey("order-p", "return-2", "", MustMoney("15")); err != nil {
		t.Fatalf("second part: %v", err)
	}
	if _, err := s.RefundWithKey("order-p", "return-3", "", MustMoney("5.01")); err != ErrRefundExceedsCharge {
		t.Fatalf("parts above the charge: want ErrRefundExceedsCharge, got %v", err)
	}
	// The rest, as the charge's own (unkeyed) refund: still capped by what the parts took.
	if _, err := s.Refund("order-p", "", MustMoney("6")); err != ErrRefundExceedsCharge {
		t.Fatalf("whole-charge refund above what is left: want ErrRefundExceedsCharge, got %v", err)
	}
	if r, err := s.Refund("order-p", "", MustMoney("5")); err != nil || !r.Refunded {
		t.Fatalf("whole-charge refund of what is left: %+v %v", r, err)
	}
	// A key names one charge's refund: the same key for another charge is a conflict, not a second payment.
	charged(t, s, "order-q", MustMoney("30"))
	if _, err := s.RefundWithKey("order-q", "return-1", "", MustMoney("10")); err != ErrReferenceConflict {
		t.Fatalf("key reused for another charge: want ErrReferenceConflict, got %v", err)
	}
	if _, err := s.RefundWithKey("order-q", " bad key", "", MustMoney("1")); err != ErrInvalidReference {
		t.Fatalf("invalid key: want ErrInvalidReference, got %v", err)
	}
}

func TestPartialRefundsSurviveARestart(t *testing.T) {
	dir, err := ioutil.TempDir("", "payment-keys")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "payments.log")
	store, err := OpenStore(path, 24*time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(100, store)
	charged(t, s, "order-r", MustMoney("20"))
	first, err := s.RefundWithKey("order-r", "return-a", "", MustMoney("8"))
	if err != nil {
		t.Fatal(err)
	}
	store2, err := OpenStore(path, 24*time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s2 := NewService(100, store2)
	if again, err := s2.RefundWithKey("order-r", "return-a", "", MustMoney("8")); err != nil || again.ID != first.ID {
		t.Fatalf("after a restart the same key must return the recorded refund: %+v %v", again, err)
	}
	if _, err := s2.RefundWithKey("order-r", "return-b", "", MustMoney("12.01")); err != ErrRefundExceedsCharge {
		t.Fatalf("after a restart the earlier part still counts: %v", err)
	}
}
