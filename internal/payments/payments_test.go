package payments_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/payments"
	"github.com/rirzoo/tomato/internal/testkit"
)

const secret = "whsec_test"

type setup struct {
	*testkit.Kit
	server               *httptest.Server
	customer, restaurant string
}

func start(t *testing.T) setup {
	k := testkit.New(t, "payments", 4)
	k.Exec(`DELETE FROM payments`) // the tests reuse event IDs, also when run with -count
	return setup{k, k.Server(func(api huma.API) {
		payments.Register(api, k.Pool, k.RDB, locations.NewStore(k.Pool, k.RDB), secret)
	}), k.Customer(), k.Restaurant(testkit.Center)}
}

// unpaid creates a PLACED order for 100 rupees.
func (s setup) unpaid() string { return s.Order(s.customer, s.restaurant, "PLACED") }

func event(id, orderID, amount string) string {
	return fmt.Sprintf(`{"id":%q,"type":"payment.succeeded","data":{"order_id":%q,"amount":%s}}`, id, orderID, amount)
}

func (s setup) sendSigned(body, signature string) (int, map[string]any) {
	s.T.Helper()
	return s.Call(s.server, "POST", "/api/payments/webhook", "", body, "X-Signature", signature)
}

// send signs the body correctly, sends it and returns the result.
func (s setup) send(body string) string {
	s.T.Helper()
	status, reply := s.sendSigned(body, payments.Sign(secret, time.Now(), []byte(body)))
	if status != 200 || reply["received"] != true {
		s.T.Fatalf("want 200, got %d %v", status, reply)
	}
	return reply["result"].(string)
}

func (s setup) wantResult(want, body string) {
	s.T.Helper()
	if got := s.send(body); got != want {
		s.T.Errorf("want %s, got %s", want, got)
	}
}

func (s setup) isPaid(orderID string) (paid bool) {
	s.T.Helper()
	s.Scan(&paid, `SELECT paid_at IS NOT NULL FROM orders WHERE id = $1`, orderID)
	return paid
}

// wantHistory checks the order's timeline and how many payments were saved.
func (s setup) wantHistory(orderID, types string, saved int) {
	s.T.Helper()
	var gotTypes string
	var gotSaved int
	s.Scan(&gotTypes, `SELECT COALESCE(string_agg(type, ',' ORDER BY id), '') FROM order_events WHERE order_id = $1`, orderID)
	s.Scan(&gotSaved, `SELECT count(*) FROM payments WHERE order_id = $1`, orderID)
	if gotTypes != types || gotSaved != saved {
		s.T.Errorf("want events %q and %d payments, got %q and %d", types, saved, gotTypes, gotSaved)
	}
}

func errorCode(reply map[string]any) any {
	e, _ := reply["error"].(map[string]any)
	return e["code"]
}

func TestValidPaymentAndReplay(t *testing.T) {
	s := start(t)
	order := s.unpaid()
	// Spaces and new lines are part of what was signed. The upper-case ID and
	// "100.0" are other spellings of the same order and amount.
	body := "{ \"id\": \"evt_valid\",\n  \"type\": \"payment.succeeded\",\n\t\"data\": {\"order_id\": \"" +
		strings.ToUpper(order) + "\", \"amount\": 100.0} }\n"
	s.wantResult("APPLIED", body)

	var paidAt, promisedAt time.Time
	s.Scan(&paidAt, `SELECT paid_at FROM orders WHERE id = $1`, order)
	s.Scan(&promisedAt, `SELECT promised_at FROM orders WHERE id = $1`, order)
	// 15 minutes of cooking plus the wait and the ride.
	if wait := promisedAt.Sub(paidAt); wait < 20*time.Minute || wait > 90*time.Minute {
		t.Errorf("promised %s after payment, which isn't sensible", wait)
	}

	s.wantResult("DUPLICATE", body)
	var after time.Time
	s.Scan(&after, `SELECT promised_at FROM orders WHERE id = $1`, order)
	if !after.Equal(promisedAt) {
		t.Error("a repeated event changed promised_at")
	}
	s.wantHistory(order, "PAID", 1)
}

func TestBadSignatures(t *testing.T) {
	s := start(t)
	order := s.unpaid()
	body := event("evt_forged", order, "100")
	now := time.Now()
	good := payments.Sign(secret, now, []byte(body))
	stamp, mac, _ := strings.Cut(good, ",")

	for name, c := range map[string]struct{ body, signature, code string }{
		"missing":             {body, "", "bad_signature"},
		"other secret":        {body, payments.Sign("guess", now, []byte(body)), "bad_signature"},
		"other body":          {event("evt_forged", order, "1"), good, "bad_signature"},
		"space added":         {body + " ", good, "bad_signature"},
		"newer time":          {body, fmt.Sprintf("t=%d,%s", now.Unix()+1, mac), "bad_signature"},
		"no time":             {body, mac, "bad_signature"},
		"no signature":        {body, stamp, "bad_signature"},
		"empty signature":     {body, stamp + ",v1=", "bad_signature"},
		"not hex":             {body, stamp + ",v1=zz", "bad_signature"},
		"two wrong ones":      {body, stamp + ",v1=00,v1=11", "bad_signature"},
		"another version":     {body, stamp + ",v0=" + strings.TrimPrefix(mac, "v1="), "bad_signature"},
		"cut short":           {body, good[:len(good)-2], "bad_signature"},
		"time not a number":   {body, "t=soon," + mac, "bad_signature"},
		"garbage":             {body, "hello", "bad_signature"},
		"broken JSON, forged": {"{oops", good, "bad_signature"},
		"empty body, forged":  {"", good, "bad_signature"},
		"too old":             {body, payments.Sign(secret, now.Add(-6*time.Minute), []byte(body)), "stale_signature"},
		"too far ahead":       {body, payments.Sign(secret, now.Add(6*time.Minute), []byte(body)), "stale_signature"},
	} {
		if status, reply := s.sendSigned(c.body, c.signature); status != 401 || errorCode(reply) != c.code {
			t.Errorf("%s: want 401 %s, got %d %v", name, c.code, status, reply)
		}
	}
	if s.isPaid(order) {
		t.Error("a rejected webhook paid for the order")
	}
	s.wantHistory(order, "", 0)

	// While a provider changes its secret, it sends two signatures.
	other := s.unpaid()
	body2 := event("evt_two_signatures", other, "100")
	stamp, mac, _ = strings.Cut(payments.Sign(secret, now, []byte(body2)), ",")
	if status, reply := s.sendSigned(body2, stamp+",v1=00,"+mac+",v0=old"); status != 200 || !s.isPaid(other) {
		t.Errorf("two signatures, one good: want 200, got %d %v", status, reply)
	}

	// A clock that is a little off is fine.
	if status, reply := s.sendSigned(body, payments.Sign(secret, now.Add(-4*time.Minute), []byte(body))); status != 200 {
		t.Errorf("signed 4 minutes ago: want 200, got %d %v", status, reply)
	}
}

func TestInvalidBodies(t *testing.T) {
	s := start(t)
	order := s.unpaid()
	unknown := "00000000-0000-4000-8000-000000000000"
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"broken JSON":    {"{oops", 422},
		"not an object":  {"[]", 422},
		"no id":          {event("", order, "100"), 422},
		"long id":        {event(strings.Repeat("x", 201), order, "100"), 422},
		"zero byte":      {`{"id":"a\u0000","type":"payment.succeeded","data":{"order_id":"` + order + `","amount":100}}`, 422},
		"no type":        {`{"id":"evt_x"}`, 422},
		"no data":        {`{"id":"evt_x","type":"payment.succeeded"}`, 422},
		"bad order":      {event("evt_x", "123", "100"), 422},
		"zero":           {event("evt_x", order, "0"), 422},
		"negative":       {event("evt_x", order, "-100"), 422},
		"text amount":    {event("evt_x", order, `"100"`), 422},
		"third decimal":  {event("evt_x", order, "100.001"), 422},
		"huge":           {event("evt_x", order, "1e300"), 422},
		"over any float": {event("evt_x", order, "1e999"), 422},
		"unknown order":  {event("evt_x", unknown, "100"), 404},
	} {
		if status, reply := s.sendSigned(c.body, payments.Sign(secret, time.Now(), []byte(c.body))); status != c.want {
			t.Errorf("%s: want %d, got %d %v", name, c.want, status, reply)
		}
	}
	s.wantResult("IGNORED", `{"id":"evt_x","type":"payment.failed","data":{"reason":"no money"}}`)
	s.wantHistory(order, "", 0)
	s.wantResult("APPLIED", event("evt_x", order, "100")) // none of the above used up the ID
}

func TestPaymentsThatDontCount(t *testing.T) {
	s := start(t)

	order := s.unpaid()
	s.wantResult("AMOUNT_MISMATCH", event("evt_less", order, "99.99"))
	if s.isPaid(order) {
		t.Error("the wrong amount paid for the order")
	}
	s.wantResult("DUPLICATE", event("evt_less", order, "100")) // same ID, so not a new payment
	s.wantResult("APPLIED", event("evt_right", order, "100"))
	s.wantResult("ALREADY_PAID", event("evt_second", order, "100"))
	s.wantResult("ALREADY_PAID", event("evt_third", order, "5")) // refund it all, whatever the amount
	s.wantHistory(order, "ALERT_PAYMENT,PAID,ALERT_REFUND,ALERT_REFUND", 4)

	var details string
	s.Scan(&details, `SELECT details->>'event_id' || ' ' || (details->>'amount') FROM order_events
		WHERE order_id = $1 AND type = 'ALERT_PAYMENT'`, order)
	if details != "evt_less 99.99" {
		t.Errorf("wrong alert details: %s", details)
	}

	cancelled := s.unpaid()
	s.Exec(`UPDATE orders SET status = 'CANCELLED' WHERE id = $1`, cancelled)
	s.wantResult("LATE", event("evt_late", cancelled, "100"))
	if s.isPaid(cancelled) {
		t.Error("a cancelled order was marked as paid")
	}
	s.wantHistory(cancelled, "ALERT_REFUND", 1)
}

// atOnce sends all the bodies at the same moment and counts each result.
func (s setup) atOnce(bodies []string) map[string]int {
	counts := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, body := range bodies {
		wg.Go(func() {
			_, reply := s.sendSigned(body, payments.Sign(secret, time.Now(), []byte(body)))
			mu.Lock()
			defer mu.Unlock()
			counts[fmt.Sprint(reply["result"])]++
		})
	}
	wg.Wait()
	return counts
}

func TestSimultaneousPayments(t *testing.T) {
	s := start(t)

	order := s.unpaid()
	var copies []string
	for range 40 { // twice the connection pool, so running out of connections would show
		copies = append(copies, event("evt_copies", order, "100"))
	}
	if got := s.atOnce(copies); got["APPLIED"] != 1 || got["DUPLICATE"] != 39 {
		t.Errorf("40 copies: want 1 APPLIED and 39 DUPLICATE, got %v", got)
	}
	s.wantHistory(order, "PAID", 1)

	order = s.unpaid()
	var different, reused []string
	for i := range 20 {
		different = append(different, event(fmt.Sprintf("evt_different_%d", i), order, "100"))
		reused = append(reused, event("evt_reused", s.unpaid(), "100"))
	}
	if got := s.atOnce(different); got["APPLIED"] != 1 || got["ALREADY_PAID"] != 19 {
		t.Errorf("20 payments for one order: want 1 APPLIED and 19 ALREADY_PAID, got %v", got)
	}
	if got := s.atOnce(reused); got["APPLIED"] != 1 || got["DUPLICATE"] != 19 {
		t.Errorf("one event for 20 orders: want 1 APPLIED and 19 DUPLICATE, got %v", got)
	}
}

func TestDocsDescribeTheWebhook(t *testing.T) {
	s := start(t)
	res, err := http.Get(s.server.URL + "/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil || !json.Valid(raw) {
		t.Fatalf("no valid OpenAPI document: %v", err)
	}
	for _, want := range []string{"X-Signature", "#/components/schemas/WebhookEvent", "order_id"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the docs don't mention %s", want)
		}
	}
	if strings.Contains(string(raw), "octet-stream") {
		t.Error("the docs show the body as a file")
	}
}
