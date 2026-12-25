// Package support answers questions about orders and shows operations what
// needs attention.
//
// Postgres decides every fact. An AI only puts those facts into words, and its
// answer is thrown away if it doesn't match them. Gemini is asked first, then
// Hive, and if neither helps the answer is built from the database alone.
package support

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/progress"
	"github.com/rirzoo/tomato/internal/web"
)

type Config struct {
	Key      string // empty: Gemini is not used
	SpareKey string // used only if Google rejects Key
	Model    string
	BaseURL  string // empty means Google; tests use a fake server

	HiveKey   string // empty: there is no backup AI
	HiveModel string
	HiveURL   string // empty means Hive; tests use a fake server
}

// Variables only so tests can shorten them.
var (
	aiTimeout   = 8 * time.Second // for all AI calls of one question together
	geminiShare = 4 * time.Second // Gemini's part of it when Hive is the backup
)

type askInput struct {
	Body struct {
		Question string `json:"question" minLength:"1" maxLength:"500" pattern:"\\S" patternDescription:"text" example:"Where is my order and why is it late?"`
		OrderID  string `json:"order_id,omitempty" format:"uuid" minLength:"36" maxLength:"36" doc:"Leave it out to ask about your latest order. Admins must send it"`
	}
}

type askOutput struct {
	Body askReply
}

// Everything except Answer comes from Postgres, never from the AI. The order
// fields are null if the user has no order to ask about.
type askReply struct {
	Answer      string     `json:"answer"`
	OrderID     *string    `json:"order_id"`
	Status      *string    `json:"status" enum:"PLACED,ACCEPTED,READY,PICKED_UP,DELIVERED,CANCELLED"`
	ETA         *time.Time `json:"eta" doc:"Null once the order is delivered or cancelled"`
	Late        *bool      `json:"late"`
	DelayReason *Reason    `json:"delay_reason" doc:"Null if the order isn't late"`
	Source      string     `json:"source" enum:"ai,database" doc:"Who wrote the answer text"`
}

func Register(api huma.API, pool *pgxpool.Pool, store *locations.Store, cfg Config) {
	google, backup := newGemini(cfg), newHive(cfg)
	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "ask-support", Method: http.MethodPost, Path: "/api/support/ask",
		Summary: "Ask where an order is or why it is late", Tags: []string{"Support"},
		Errors: []int{http.StatusNotFound, http.StatusUnprocessableEntity, http.StatusTooManyRequests},
	}), func(ctx context.Context, in *askInput) (*askOutput, error) {
		user := auth.From(ctx)
		orderID := strings.ToLower(in.Body.OrderID)
		if orderID == "" {
			var err error
			if orderID, err = latestOrder(ctx, pool, user); err != nil {
				return nil, err
			}
			if orderID == "" {
				return &askOutput{Body: askReply{Answer: noOrder(user), Source: "database"}}, nil
			}
		}
		f, err := readFacts(ctx, pool, store, user, orderID)
		if err != nil {
			return nil, err
		}
		reply := askReply{
			OrderID: &f.OrderID, Status: &f.Status, ETA: f.ETA, Late: &f.Late, DelayReason: f.Reason, Source: "ai",
		}
		var ok bool
		if reply.Answer, ok = askAI(ctx, google, backup, in.Body.Question, f); !ok {
			reply.Answer, reply.Source = plainAnswer(f), "database"
		}
		return &askOutput{Body: reply}, nil
	})
	registerOps(api, pool, store)
}

// askAI tries Gemini, then Hive. It returns false if neither gave an answer we
// can use. A provider without a key says no at once.
func askAI(ctx context.Context, google *gemini, backup *hive, question string, f facts) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, aiTimeout)
	defer cancel()
	geminiTime := aiTimeout
	if backup.key != "" {
		geminiTime = geminiShare // leave the rest for Hive
	}
	geminiCtx, cancelGemini := context.WithTimeout(ctx, geminiTime)
	defer cancelGemini()
	if text, ok := google.answer(geminiCtx, question, f); ok {
		return text, true
	}
	return backup.answer(ctx, question, f)
}

// latestOrder picks the order a question is most likely about, or "".
func latestOrder(ctx context.Context, pool *pgxpool.Pool, user auth.User) (string, error) {
	var query string
	switch user.Role {
	case auth.Customer:
		query = `SELECT id::text FROM orders WHERE customer_id = $1 ORDER BY created_at DESC LIMIT 1`
	case auth.Restaurant:
		query = `SELECT id::text FROM orders WHERE restaurant_id = $1 AND paid_at IS NOT NULL ORDER BY created_at DESC LIMIT 1`
	case auth.Rider: // the order they are carrying comes before one they still have to collect
		query = `SELECT id::text FROM orders WHERE rider_id = $1 AND status IN ('READY', 'PICKED_UP')
			ORDER BY status = 'PICKED_UP' DESC, ready_at LIMIT 1`
	default:
		return "", web.Fail(http.StatusUnprocessableEntity, "order_id_required", "Say which order you mean: send its order_id.")
	}
	var id string
	err := pool.QueryRow(ctx, query, user.ID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func noOrder(user auth.User) string {
	switch user.Role {
	case auth.Restaurant:
		return "You have no paid orders yet. New ones appear as soon as the customer has paid."
	case auth.Rider:
		return "You have no delivery right now. Accept an offer and I can tell you about that order."
	}
	return "You don't have any orders yet. Once you place one, I can tell you where it is."
}

// readFacts checks that the user may see the order before anything about it is
// used, including by the AI.
func readFacts(ctx context.Context, pool *pgxpool.Pool, store *locations.Store, user auth.User, orderID string) (facts, error) {
	p, err := progress.Read(ctx, pool, store, orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return facts{}, web.Fail(http.StatusNotFound, "order_not_found", "There is no order with this ID.")
	}
	if err != nil {
		return facts{}, err
	}
	f := facts{Progress: p, Stage: stageOf(p), Asker: user.Role}
	allowed := user.Role == auth.Admin || user.ID == p.CustomerID || user.ID == p.RiderID ||
		user.ID == p.RestaurantID && p.PromisedAt != nil // restaurants see an order once it is paid
	if !allowed {
		return facts{}, web.Fail(http.StatusForbidden, "not_your_order", "You can only ask about your own orders.")
	}
	if p.Late {
		reasons, err := readReasons(ctx, pool, []string{orderID})
		if err != nil {
			return facts{}, err
		}
		reason := reasons[orderID]
		f.Reason = &reason
	}
	return f, nil
}
