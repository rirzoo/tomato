# Tomato Live

A backend for food-order dispatch and live rider tracking, built for Round 2 of the India AI Open (Software Engineer Backend, Build level).

When food is ready, Tomato Live offers the order to the nearest available rider. If the rider doesn't accept within 30 seconds, it moves to the next one. An order never goes to two riders, a rider never goes over capacity, and the customer follows the rider live with an ETA.

> Status, 25 Dec 2026: live at https://34.93.207.63.sslip.io, running on Google Cloud.

[ARCHITECTURE.md](ARCHITECTURE.md) has the diagrams, data model and trade-offs.

## Try it in the browser

Open https://34.93.207.63.sslip.io and press **Start an order**. No login is needed. You play the customer, the restaurant and three riders, and watch the order move on a map. Press **Ignore** on an offer to see it go to another rider after 30 seconds. The payment is pretend. The page signs it with the contest's published test secret.

## Stack

Go, Postgres, Redis, Caddy, Gemini (with DeepSeek on Hive as the backup), Prometheus and Grafana, running in Docker on Google Cloud. The API uses Go's standard HTTP server with [Huma](https://huma.rocks). Huma checks incoming requests and generates the `/docs` page from the code.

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
| Demo page: play a whole order on a live map | Working |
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

Every error has the same shape: `{"error": {"code", "message", "details", "retryable"}}`. `retryable` is true when the same request may succeed later, such as after too many requests or a problem on our side.

## Setup

You need Docker with Compose. Copy the example settings, fill in the empty values, and start everything:

```bash
cp .env.example .env
docker compose up --build
```

`.env.example` explains how to generate each secret. The Gemini and Hive keys are optional: without either, support answers come straight from the database.

| Address | What is there |
|---|---|
| http://127.0.0.1:8080 | Demo page |
| http://127.0.0.1:8080/docs | Interactive API docs |
| http://127.0.0.1:8080/health | Whether Postgres and Redis are up |
| http://127.0.0.1:3000 | Grafana charts. User `admin`, password `GRAFANA_PASSWORD` from `.env` |

## Run it on Google Cloud

You need `gcloud`, Terraform, Docker, and a Google Cloud project with billing turned on. This costs money: about ₹16,100 for 23 December to 31 January.

1. Copy `infra/terraform.tfvars.example` to `infra/terraform.tfvars` and fill it in.
2. Create the server and database:

   ```bash
   cd infra
   export GOOGLE_OAUTH_ACCESS_TOKEN=$(gcloud auth print-access-token)
   export TF_VAR_db_password=...   # the same as POSTGRES_PASSWORD in .env.cloud
   terraform init
   terraform apply
   ```

3. Copy `.env.example` to `.env.cloud`, fill it in, and add the settings listed at the top of `deploy/deploy.sh`.
4. Release the code:

   ```bash
   deploy/deploy.sh
   ```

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
