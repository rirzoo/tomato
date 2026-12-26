# Tomato Live

The backend that gets a cooked meal to the right rider. When food is ready, it offers the order to the nearest rider with room. If that rider doesn't accept within 30 seconds, the offer moves to the next one. The customer follows the rider on a live map with an arrival time.

Built for Round 2 of the India AI Open, Software Engineer Backend, Build level.

| | |
|---|---|
| **Live** | https://34.93.207.63.sslip.io |
| **API docs** | https://34.93.207.63.sslip.io/docs |
| **How it works** | [ARCHITECTURE.md](ARCHITECTURE.md): diagrams, data model, trade-offs |

**Contents:** [Try it](#try-it) · [Test logins](#test-logins) · [How it works](#how-it-works) · [Feature status](#feature-status) · [Load tests](#load-tests) · [API](#api) · [Run it yourself](#run-it-yourself) · [Known limits](#known-limits) · [AI usage log](#ai-usage-log)

## Try it

Open the live link and press **Start an order**. No login is needed. You play the customer, the restaurant and three riders.

1. Choose dishes, place the order and pay. The payment is pretend: the page signs it with the contest's published test secret.
2. Accept the order as the restaurant and mark the food ready.
3. A rider gets an offer. Press **Ignore**. The offer goes to another rider when the 30 seconds are up.
4. Accept, and follow the ride on the map. Ask "Where is my order?" at any time.
5. Open **What the backend did** to see each step with its time.

## Test logins

All four use the password `3fbef1a0cca7`.

| Email | Role |
|---|---|
| `customer@tomato.test` | Customer |
| `restaurant@tomato.test` | Restaurant, with a menu |
| `rider@tomato.test` | Rider, up to 2 orders at once |
| `admin@tomato.test` | Operations |

Send the email and password to `POST /api/auth/login`. In `/docs`, paste the token you get into the token field. To create more users, call `POST /api/eval/actors`, which returns their tokens.

## How it works

```mermaid
flowchart LR
  C["Customers, restaurants,<br/>riders"] --> E["Caddy<br/>HTTPS"]
  E --> A["API<br/>2 copies"]
  A --> P[("Postgres<br/>orders and the queue")]
  A --> R[("Redis<br/>rider positions")]
  P -- "an order is ready" --> W["Dispatch workers<br/>2 copies"]
  W -- "who is near?" --> R
  W -- "save the offer" --> P
  A --> G["Gemini<br/>words the support answers"]
```

**An order can't go to two riders.** Every change locks the order first, then its offer, then the rider. The database also has a rule of its own: one live offer per order. A bug in our code would cause an error, not a double assignment.

**A late accept changes nothing.** Accepting and expiring lock the same offer, so only one of them can win. The rider who is too late gets a `409` with the code `offer_expired`.

**Location pings stay cheap.** Each ping replaces the rider's last position in Redis, so the stored data doesn't grow and Postgres isn't touched. If Redis is down, positions go to a small table in Postgres and dispatch continues.

**The AI can't invent a status.** Gemini looks up the order through two functions in our code and writes only the answer text. The status, the arrival time and the delay reason in the reply come from the database. If the text doesn't match them, the customer gets a plain answer from the database instead.

**Stack:** Go with [Huma](https://huma.rocks), Postgres, Redis, Caddy, Gemini, Prometheus and Grafana, in Docker on Google Cloud.

## Feature status

| | Feature | Status | Code |
|---|---|---|---|
| M1 | Login with four roles, input checks, one error format | Working | `internal/auth`, `internal/web` |
| M2 | Order states, cancellation rules, no duplicate orders | Working | `internal/orders` |
| M3 | Rider positions, offline after 60 silent seconds | Working | `internal/locations` |
| M4 | Dispatch to the nearest rider, 30-second offers | Working | `internal/dispatch` |
| M5 | Live tracking with a changing arrival time | Working | `internal/tracking`, `internal/eta` |
| M6 | Signed payment webhook, repeats ignored | Working | `internal/payments` |
| M7 | AI support answers and delay reasons | Working | `internal/support` |
| G1 | Tests for dispatch races | Working | `internal/dispatch/dispatch_test.go` |
| G2 | Simulator with 200 orders and 100 riders | Working | `cmd/simulate` |
| Bonus | Rate limiting | Working | `internal/ratelimit` |
| Bonus | Two orders batched on one route | Not built | |
| Bonus | Surge-aware assignment | Not built | |
| Extra | Demo page | Working | `internal/demo` |

## Load tests

Measured on 24 Dec 2026 against the live server, which has 2 CPUs. In the second test, we killed a worker, an API copy and Redis while orders were coming in, then restarted each one 20 to 30 seconds later.

| | Normal load | Rider shortage with failures |
|---|---:|---:|
| Orders in 2 minutes | 300 | 500 |
| Riders, up to 2 orders each | 100 | 80 |
| Orders delivered | 300 | 500 |
| Orders given to two riders | 0 | 0 |
| Riders over capacity | 0 | 0 |
| Late accepts that worked | 0 | 0 |
| Forged payments that worked | 0 | 0 |
| Server errors (5xx) | 0 of 29,332 requests | 1 of 41,759 requests |
| Accept an offer, 95% within | 43 ms | 44 ms |
| Average server CPU | 18% | 18% |

[ARCHITECTURE.md](ARCHITECTURE.md#load-tests) has the rest of the numbers.

## API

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

### What we decided where the brief is open

| Question | Our answer |
|---|---|
| What does an order look like? | `{"restaurant_id": "…", "items": [{"item_id": "…", "quantity": 2}], "dropoff": {"lat": 12.98, "lng": 77.6}}`. Item IDs come from the restaurant's menu, and the server sets their prices. A dish that isn't on the menu can instead be sent as `{"name": "…", "price": 45, "quantity": 1}`. `dropoff` is optional if the customer has a home address |
| When does an order count? | It is saved at once, but the restaurant can't see or accept it until the payment arrives. Unpaid orders are cancelled after 15 minutes |
| Who can cancel? | The customer until the restaurant accepts, the restaurant until the food is ready, and an admin until the rider picks it up |
| How far do we look for a rider? | 3 km at first, then 1 km more for every 15 seconds of waiting, up to 10 km |
| What if no rider is free? | The order keeps its place in line and is never dropped. The longest wait goes first |
| What if a rider goes silent? | Operations gets an alert, and an admin can release the order before pickup. We never reassign it automatically |
| What does a late accept get? | `409` with the code `offer_expired` |
| How old may a webhook be? | 5 minutes |
| What do errors look like? | `{"error": {"code", "message", "details", "retryable"}}`. `retryable` is true when the same request may succeed later |

## Run it yourself

You need Docker with Compose. This creates `.env` with fresh random secrets and starts everything:

```bash
{ grep -vE '^(JWT_SECRET|POSTGRES_PASSWORD|GRAFANA_PASSWORD|DEMO_PASSWORD)=' .env.example
  for name in JWT_SECRET POSTGRES_PASSWORD GRAFANA_PASSWORD DEMO_PASSWORD; do
    echo "$name=$(openssl rand -hex 32)"
  done; } > .env
docker compose up --build
```

The first start took about 90 seconds on our laptop. `.env.example` explains every setting. The Gemini and Hive keys are optional: without them, support answers come straight from the database. Never commit `.env`.

| Address | What is there |
|---|---|
| http://127.0.0.1:8080 | Demo page |
| http://127.0.0.1:8080/docs | Interactive API docs |
| http://127.0.0.1:8080/health | Whether Postgres and Redis are up |
| http://127.0.0.1:3000 | Grafana charts. User `admin`, password `GRAFANA_PASSWORD` from `.env` |

### Tests

The tests use their own Postgres and Redis, which run in memory. You need Go 1.26.

```bash
docker compose -f compose.test.yaml up -d --wait
go test -race ./...
```

### Simulator

The simulator plays customers, restaurants and riders against the running backend. It also tries things that must fail, such as forged payments and late accepts, then checks that no rule was broken.

```bash
export WEBHOOK_SECRET=whsec_aiopen_r2_test
go run ./cmd/simulate -quick                      # 30 orders, about 40 seconds
go run ./cmd/simulate -orders 200 -riders 100     # 200 orders in 2 minutes
```

### Google Cloud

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
4. Release the code with `deploy/deploy.sh`. `deploy/deploy.sh VERSION` goes back to an earlier version.

## Known limits

- **One server.** If the machine goes down, everything stops until it restarts. After a test reboot, it was back in 33 seconds.
- **Free AI tier.** Gemini's free tier refuses calls after about 7 questions a minute, and some answers are slow. If there is no answer after 8 seconds, or Gemini refuses, the customer gets the plain answer from the database. A backup model, DeepSeek on Hive, is written but not switched on.
- **Straight-line distances.** The arrival time uses the straight-line distance times 1.3 at 20 km/h, not real roads or traffic.
- **Dishes that aren't on the menu.** The brief doesn't say what a test order looks like, so we also accept a dish with its own name and price, up to ₹10,000. A real shop would sell only from its menu.
- **Pretend payments.** There is no real payment provider or refund. Cancelling a paid order alerts operations.

## AI usage log

I built this with Claude Code, Anthropic's coding assistant. It wrote nearly all of the code, tests and documentation. I set the direction, made or approved the decisions below, and approved each commit and release.

| Tool | Used for |
|---|---|
| Claude Opus 5.6, in Claude Code | Design discussions, code, tests, load tests, deployment, docs |
| Claude Sonnet 5.6 and Haiku 5.5, as helpers inside Claude Code | Separate smaller tasks, and rewording docs and commit messages |
| Gemini 3.5 Flash-Lite | Part of the product: it words the support answers |

**Decisions I made or approved**

- An order doesn't count until its payment arrives.
- Who may cancel an order, and until when.
- If a rider goes silent, operations is alerted and an admin releases the order. The system never does it on its own.
- An order goes back to riders who ignored it only after everyone else in range was asked.
- One program instead of microservices, and one server on Google Cloud, set up with Terraform.
- Dishes ordered by their menu ID always cost our price. We also accept other dishes with their name and price in the request, since the brief doesn't say what the test orders contain.

**How the AI's work was checked**

- The Go tests, 89 by now, ran with the race detector before each push. The dispatch tests let many workers compete for few riders, and kill or freeze workers halfway.
- The simulator checks the rules twice: in the replies the riders got, and in the database.
- Load tests ran against the live server while parts of it were being killed.

**Where the AI was wrong, or its idea didn't hold up**

- Its simulator gave every ride the same length, so it couldn't show whether a matching rule was better. We made rides depend on distance.
- We tested a smarter matching rule that gives a freed rider the closest of the 10 oldest orders. It cut the average wait by less than 5%, and the longest wait often grew, so we left it out.
- Its first version of resumable tracking could lose a status update if a database read failed. It was rewritten to try again.
- The first map on the demo page showed "API key required" instead of streets. The tests had passed. Only a screenshot showed the problem.
