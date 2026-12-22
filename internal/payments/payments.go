// Package payments receives the payment provider's webhook: a request the
// provider sends us when a customer has paid.
//
// Anyone on the internet can call it, so the signature decides whether to
// believe it. Providers also send the same event more than once, so each event
// ID is saved and counts only the first time.
package payments

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/events"
	"github.com/rirzoo/tomato/internal/live"
	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/progress"
	"github.com/rirzoo/tomato/internal/web"
)

const (
	succeeded = "payment.succeeded"
	maxAmount = 1e8 // the database column holds amounts below this
)

// What we did with an event. All but ignored and duplicate are saved with it.
const (
	applied        = "APPLIED"
	late           = "LATE" // the order was already cancelled
	alreadyPaid    = "ALREADY_PAID"
	amountMismatch = "AMOUNT_MISMATCH"
	duplicate      = "DUPLICATE"
	ignored        = "IGNORED"
)

type webhookInput struct {
	Signature string `header:"X-Signature" doc:"t=<unix seconds>,v1=<hex HMAC-SHA256(secret, \"<t>.<raw body>\")>"`
	// The exact bytes that were signed. Huma hands them over unchecked, so
	// nothing looks inside the body before we know who sent it.
	RawBody []byte
}

type webhookEvent struct {
	ID   string      `json:"id" minLength:"1" maxLength:"200" doc:"The provider's event ID. A repeated ID changes nothing" example:"evt_1"`
	Type string      `json:"type" doc:"Any other type is acknowledged and ignored" example:"payment.succeeded"`
	Data paymentData `json:"data"`
}

type paymentData struct {
	OrderID string  `json:"order_id" format:"uuid"`
	Amount  float64 `json:"amount" exclusiveMinimum:"0" doc:"Rupees. Must equal the order's total" example:"250.00"`
}

type webhookOutput struct {
	Body struct {
		Received bool   `json:"received"`
		Result   string `json:"result" enum:"APPLIED,LATE,ALREADY_PAID,AMOUNT_MISMATCH,DUPLICATE,IGNORED"`
	}
}

func Register(api huma.API, pool *pgxpool.Pool, rdb *redis.Client, store *locations.Store, secret string) {
	const path = "/api/payments/webhook"
	huma.Register(api, huma.Operation{
		OperationID: "payment-webhook", Method: http.MethodPost, Path: path,
		Summary: "Payment provider reports a payment", Tags: []string{"Payments"},
		Description: "Needs no login: the signature proves who sent it. Every genuine event gets a 200, " +
			"even if it doesn't pay for the order, because an error would make the provider send it again.",
		Errors: []int{http.StatusUnauthorized, http.StatusNotFound},
	}, func(ctx context.Context, in *webhookInput) (*webhookOutput, error) {
		if err := verify(secret, in.Signature, in.RawBody); err != nil {
			return nil, err
		}
		event, err := parse(in.RawBody)
		if err != nil {
			return nil, err
		}
		result := ignored
		if event.Type == succeeded {
			if result, err = record(ctx, pool, store, event); err != nil {
				return nil, err
			}
		}
		if result == applied {
			live.OrderChanged(ctx, rdb, event.Data.OrderID)
		}
		out := &webhookOutput{}
		out.Body.Received, out.Body.Result = true, result
		return out, nil
	})

	// Huma documents a RawBody as a plain file, so describe the JSON here.
	// Required is off so that an empty body also fails on its signature (401).
	body := api.OpenAPI().Paths[path].Post.RequestBody
	body.Required = false
	body.Content = map[string]*huma.MediaType{"application/json": {
		Schema: api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[webhookEvent](), true, "PaymentEvent"),
	}}
}

// parse reads and checks a body whose signature is already verified.
func parse(raw []byte) (webhookEvent, error) {
	var e webhookEvent
	// Data stays unread until we know the type: other types have other data.
	var outer struct {
		ID   string          `json:"id"`
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &outer) != nil {
		return e, invalid("The body must be a JSON object with id, type and data.")
	}
	e.ID, e.Type = outer.ID, outer.Type
	// Postgres can't store a zero byte in text.
	if e.ID == "" || utf8.RuneCountInString(e.ID) > 200 || strings.Contains(e.ID, "\x00") {
		return e, invalid("id must be 1 to 200 characters.")
	}
	if e.Type == "" {
		return e, invalid("type is missing.")
	}
	if e.Type != succeeded {
		return e, nil
	}
	if json.Unmarshal(outer.Data, &e.Data) != nil {
		return e, invalid("data must have an order_id and a numeric amount.")
	}
	var id pgtype.UUID
	if id.Scan(e.Data.OrderID) != nil {
		return e, invalid("data.order_id must be a UUID.")
	}
	e.Data.OrderID = id.String() // the same spelling everywhere, whatever case was sent
	// Rounding a third decimal could turn a wrong amount into the right one.
	amount := e.Data.Amount
	if amount <= 0 || amount >= maxAmount || math.Round(amount*100)/100 != amount {
		return e, invalid("data.amount must be above 0, below 100000000 and have at most 2 decimals.")
	}
	return e, nil
}

func invalid(message string) error { return huma.Error422UnprocessableEntity(message) }

// record saves the event and what it means for the order, in one transaction.
func record(ctx context.Context, pool *pgxpool.Pool, store *locations.Store, e webhookEvent) (string, error) {
	orderID, amount := e.Data.OrderID, e.Data.Amount

	// Work out the ETA before the transaction, so the order stays locked only
	// for a moment.
	// Payment doesn't change it: an unpaid order's ETA assumes cooking starts now.
	estimate, err := progress.Read(ctx, pool, store, orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", web.Fail(http.StatusNotFound, "order_not_found", "There is no such order.")
	}
	if err != nil {
		return "", err
	}

	var result string
	err = db.InTx(ctx, pool, func(tx pgx.Tx) error {
		// The lock makes payments and cancellations of one order take turns.
		var status string
		var paid, amountMatches bool
		err := tx.QueryRow(ctx, `
			SELECT status, paid_at IS NOT NULL, total = $2::numeric
			FROM orders WHERE id = $1 FOR UPDATE`, orderID, amount).Scan(&status, &paid, &amountMatches)
		if err != nil {
			return err
		}

		// If the order can't take a payment at all, the whole amount must go
		// back, so that matters more than whether the amount is right.
		switch {
		case paid:
			result = alreadyPaid
		case status == "CANCELLED":
			result = late
		case !amountMatches:
			result = amountMismatch
		default:
			result = applied
		}

		// The order's lock doesn't cover the same event sent for two different
		// orders. The primary key does: the second insert waits for the first
		// transaction to finish, then adds nothing.
		tag, err := tx.Exec(ctx, `
			INSERT INTO payments (event_id, order_id, amount, result) VALUES ($1, $2, $3, $4)
			ON CONFLICT (event_id) DO NOTHING`, e.ID, orderID, amount, result)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			result = duplicate
			return nil
		}

		eventType := events.AlertRefund
		switch result {
		case amountMismatch:
			eventType = events.AlertPayment
		case applied:
			eventType = events.Paid
			_, err := tx.Exec(ctx, `UPDATE orders SET paid_at = clock_timestamp(), promised_at = $2 WHERE id = $1`,
				orderID, estimate.ETA)
			if err != nil {
				return err
			}
		}
		return events.Add(ctx, tx, events.Event{OrderID: orderID, Type: eventType,
			Details: map[string]any{"event_id": e.ID, "amount": amount, "result": result}})
	})
	return result, err
}
