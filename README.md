# Tomato Live

A backend for food-order dispatch and live rider tracking, built for Round 2 of the India AI Open (Software Engineer Backend, Build level).

When food is ready, Tomato Live offers the order to the nearest available rider. If the rider doesn't accept within 30 seconds, it moves to the next one. An order never goes to two riders, a rider never goes over capacity, and the customer follows the rider live with an ETA.

> Status, 22 Dec 2026: the backend is built and runs on one machine with Docker. There is no live link yet.

[ARCHITECTURE.md](ARCHITECTURE.md) has the diagrams, data model and trade-offs.

## Stack

Go, Postgres, Redis, Caddy, Gemini, Prometheus and Grafana, running in Docker on Google Cloud. The API uses Go's standard HTTP server with [Huma](https://huma.rocks). Huma checks incoming requests and generates the `/docs` page from the code.

## Features

| Feature | Status |
|---|---|
| Login with four roles: customer, restaurant, rider, admin | Working |
| Order states, with illegal moves rejected and no duplicate orders | Working |
| Rider location pings and offline detection after 60 seconds | Working |
| Dispatch to the nearest rider, with a 30-second offer | Working |
| Live tracking and ETA | Working |
| Signed payment webhook | Working |
| AI support answers from real order data | Working |
| Dispatch race tests | Working |
| Simulator with 200 orders and 100 riders | Working |
| Bonus: rate limiting | Working |
| Bonus: two-order batching, surge-aware dispatch | Planned |

## API

Interactive docs are at `/docs`.

| Endpoint | Purpose |
|---|---|
| `POST /api/auth/login` | Log in and get a token |
| `GET /api/restaurants/:id/menu` | List a restaurant's items and prices |
| `POST /api/orders` | Place an order, with an `Idempotency-Key` header |
| `GET /api/orders/:id` | Get an order |
| `POST /api/orders/:id/status` | Move an order to its next state |
| `GET /api/orders/:id/track` | Follow an order live, using Server-Sent Events |
| `POST /api/riders/:id/location` | Send a rider's location |
| `GET /api/riders/:id/offers` | List a rider's offers |
| `POST /api/riders/:id/offers/:offerId/accept` | Accept an offer |
| `POST /api/payments/webhook` | Receive a signed payment event |
| `POST /api/support/ask` | Ask where an order is or why it is late |
| `POST /api/orders/:id/release` | Take an order back from a silent rider (admin) |
| `GET /api/ops/alerts` | Problems that need a person (admin) |
| `GET /api/ops/delays` | Late orders and why (admin) |
| `POST /api/eval/actors` | Create test users, only when enabled |
| `GET /health` | Check that the service is up |

The contest brief does not fix the order body. Ours is:

```json
{
  "restaurant_id": "…",
  "items": [{"item_id": "…", "quantity": 2}],
  "dropoff": {"lat": 12.98, "lng": 77.6}
}
```

Item IDs come from the restaurant's menu, and the server sets the prices. `dropoff` is optional if the customer has a home address. Totals and payment amounts are in rupees.

Every error has the same shape: `{"error": {"code", "message", "details"}}`.

## Setup

You need Docker with Compose. Copy the example settings, fill in the empty values, and start everything:

```bash
cp .env.example .env
docker compose up --build
```

`.env.example` explains how to generate each secret. The Gemini key is optional: without it, support answers come straight from the database.

| Address | What is there |
|---|---|
| http://127.0.0.1:8080/docs | Interactive API docs |
| http://127.0.0.1:8080/health | Whether Postgres and Redis are up |
| http://127.0.0.1:3000 | Grafana charts. User `admin`, password `GRAFANA_PASSWORD` from `.env` |

## Demo logins

If `DEMO_PASSWORD` is set, these logins are created at startup, all with that password:

| Email | Role |
|---|---|
| `customer@tomato.test` | Customer |
| `restaurant@tomato.test` | Restaurant, with a menu |
| `rider@tomato.test` | Rider, up to 2 orders at once |
| `admin@tomato.test` | Operations |

Send your email and password to `POST /api/auth/login`, then put the token in the `Authorization: Bearer <token>` header. In `/docs`, paste it under the token field.

## Tests and simulator

The tests use a real Postgres and Redis. They run in memory and never touch your data:

```bash
docker compose -f compose.test.yaml up -d --wait
go test -race ./...
```

The simulator plays customers, restaurants and riders against the running backend. It also tries actions that must fail, such as forged payments and late accepts. Then it checks that no order went to two riders and no rider went over capacity:

```bash
export WEBHOOK_SECRET=whsec_aiopen_r2_test
go run ./cmd/simulate -quick                      # 30 orders, about 40 seconds
go run ./cmd/simulate -orders 200 -riders 100     # 200 orders in 2 minutes
```
