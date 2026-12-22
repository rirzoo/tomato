# Architecture

> **Status, 22 Dec 2026:** this is the design. No application code exists yet, and nothing here has been measured.

Tomato Live takes food orders, finds a rider for each one once the food is ready, and shows the customer where the rider is. Three rules must always hold:

- an order never goes to two riders
- a rider never holds more orders than their capacity
- the customer sees live rider movement and an ETA

## Overview

```mermaid
flowchart TB
  subgraph USERS["1. Who uses the system"]
    direction LR
    CUST["Customer<br/>orders food and watches<br/>it arrive"]
    REST["Restaurant<br/>sees an order once it is paid,<br/>says when the food is ready"]
    RIDER["Rider<br/>sends their location every 5 seconds<br/>and accepts delivery offers"]
    OPS["Operations team<br/>gets alerts, sees why orders are late<br/>and frees stuck orders"]
    PAY["Payment provider (mock)<br/>tells us when an order is paid"]
  end

  subgraph VM["Our server: one Google Cloud machine in Mumbai"]
    direction TB
    CADDY["2. Front door (Caddy)<br/>keeps the connection secure<br/>and passes requests to the API"]
    subgraph API["3. The API (Go). N copies for the busiest time + 1 spare, starting with 2 in total"]
      direction TB
      CHECK["Entry check<br/>Who are you? Are you allowed?<br/>Are you sending too many requests?"]
      PMT["Payments<br/>checks that the message is genuine<br/>and ignores repeats"]
      ORD["Orders and menus<br/>shows menus, creates each order only<br/>once and allows only valid status changes"]
      LOC["Locations<br/>receives where each rider is"]
      OFF["Offers<br/>shows riders their offers<br/>and handles accepting them"]
      TRK["Live tracking<br/>shows the customer where the rider is<br/>and when to expect the food"]
      SUP["AI support<br/>answers questions using<br/>real order data"]
    end
    WORK["4. Dispatch workers<br/>N for the busiest time + 1 spare,<br/>starting with 2 in total<br/>They find a rider for each ready order,<br/>starting with the one waiting longest"]
    REDIS["5. Fast, short-lived data (Redis)<br/>where riders are now, live updates<br/>and request counts"]
    MON["7. Monitoring (Prometheus, Grafana)<br/>charts of speed, waiting times<br/>and server load"]
  end

  PG["6. Permanent records (Postgres)<br/>users, menus, orders, payments, riders, offers,<br/>orders waiting for a rider<br/>and the history of each order"]
  GEM["Gemini<br/>writes the support answers"]

  CUST --> CADDY
  REST --> CADDY
  RIDER --> CADDY
  OPS --> CADDY
  PAY --> CADDY
  CADDY -->|"requests from people"| CHECK
  CADDY -->|"payment messages"| PMT
  CHECK --> ORD
  CHECK --> LOC
  CHECK --> OFF
  CHECK --> TRK
  CHECK --> SUP

  CHECK -->|"counts requests"| REDIS
  ORD -->|"saves the order"| PG
  PMT -->|"marks the order as paid"| PG
  OFF -->|"gives the order to one rider"| PG
  LOC -->|"saves the latest location"| REDIS
  LOC -.->|"backup if Redis is down"| PG
  REDIS -->|"the rider has moved"| TRK
  SUP -->|"looks up the order"| PG
  SUP -->|"asks for an answer"| GEM

  PG -->|"next order that needs a rider"| WORK
  WORK -->|"which riders are nearest?"| REDIS
  WORK -->|"saves the offer"| PG

  API -.->|"performance numbers"| MON
  WORK -.->|"performance numbers"| MON
```

| Part | Job |
|---|---|
| Caddy | Handles HTTPS and passes requests to the API |
| API (Go) | Checks login, role and rate limit, then handles orders, payments, locations, offers, tracking and support |
| Dispatch workers | Find riders for ready orders, outside any HTTP request |
| Postgres (Cloud SQL) | Permanent records, and the queue of orders waiting for a rider |
| Redis | Current rider positions, live updates and rate-limit counters |
| Gemini | Writes support answers from order data we look up |
| Prometheus and Grafana | Metrics and charts |

The API and the workers are one Go program, started in different modes as separate processes. Everything except Cloud SQL and Gemini runs in Docker on one Compute Engine VM in Mumbai.

We run enough copies to handle the busiest time, plus one spare, within the available CPU cores. We start with 2 API copies and 2 workers. That assumes one of each can handle the peak. A single Go process already uses every CPU core, so the second copy is mainly a backup in case one dies. Load tests will set the final number.

## Life of an order

```mermaid
flowchart TB
  PLACED["Customer places an order (PLACED)<br/>The restaurant can't see it yet"] --> PAID{"Paid the right amount<br/>within 15 minutes?"}
  PAID -->|"no"| CANCEL["The order is cancelled<br/>If payment comes later, the team refunds it"]
  PAID -->|"yes"| COOK["We save the promised delivery time<br/>The restaurant accepts the order<br/>and cooks the food"]
  COOK --> READY["The food is ready (READY)"] --> WAITING["The order waits for a rider<br/>It is never dropped"]
  WAITING --> CLAIM["A dispatch worker picks the order<br/>that has waited longest<br/>No other worker can take it too"]
  CLAIM --> NEAR["Find the nearest riders who sent<br/>a location in the last 60 seconds<br/>We search within 3 km at first,<br/>then wider as the wait grows, up to 10 km"]
  NEAR --> FOUND{"Is there a rider with room?<br/>Riders who already missed<br/>this order are asked last"}

  FOUND -->|"no: try again in 5 seconds<br/>and move on to the next order"| WAITING
  FOUND -->|"yes"| RES["Offer the order to that rider<br/>and hold a place for it<br/>so they can't go over their limit"]
  RES --> WAIT{"Does the rider accept<br/>or does time run out?"}

  WAIT -->|"rider accepts"| LOCK{"Is the offer still open<br/>and less than 30 seconds old?"}
  WAIT -->|"30 seconds pass"| EXP["The offer ends<br/>and the rider's place is free again"]
  EXP -->|"the order keeps its place in line"| WAITING

  LOCK -->|"yes"| WIN["The order now belongs to this rider<br/>The customer is told right away"]
  LOCK -->|"no, too late"| LOSE["The rider is told it is too late<br/>Nothing changes for the order"]

  WIN --> SILENT{"Has the rider sent no location<br/>for 60 seconds?"}
  SILENT -->|"no"| DONE["The order is delivered or cancelled<br/>The rider has room again"]
  SILENT -->|"yes"| ALERT["Alert the operations team<br/>We never reassign automatically"]
  ALERT -->|"food not picked up: an admin<br/>can free the order"| WAITING
  ALERT -->|"food picked up: the team<br/>contacts the rider"| DONE
  DONE -->|"check waiting orders at once"| WAITING

  RULE["Safety rule in the database<br/>An order can have only one<br/>open or accepted offer"] -.-> RES
  RULE -.-> LOCK
```

`PLACED → ACCEPTED → READY → PICKED_UP → DELIVERED`, plus `CANCELLED`. Any other move is rejected.

An order is saved as `PLACED` before payment because the payment webhook refers to its ID. The restaurant can't see or accept it until payment succeeds. Unpaid orders are cancelled after 15 minutes.

The cancel rules depend on how far the order has gotten. A customer can cancel until the restaurant accepts. A restaurant can cancel until the food is ready. An admin can cancel until the rider picks it up. After pickup, no one can cancel. If the order was paid, cancelling it alerts operations to refund it.

Payment counts only if the amount matches the order's total. If it doesn't, the order stays unpaid and operations is alerted.

When payment succeeds, the first ETA is saved as `promised_at` and never changes. An order is late once its current ETA, or its actual delivery, is past that time.

## How dispatch stays safe

1. When an order becomes `READY`, its dispatch job is saved in the same transaction, so neither can exist without the other.
2. A worker takes the order that has waited longest and asks Redis for the nearest riders seen in the last 60 seconds. The search starts within 3 km of the restaurant and grows by 1 km for every 15 seconds the order waits, up to 10 km. Riders who already let an offer for this order expire are asked last, after the others in range. A rider who is released from the order is never offered it again.
3. The worker locks the rider's row, checks capacity, reserves a slot and saves the offer in one transaction. A pending offer uses a slot, so a rider who accepts in time always has room.
4. The rider has 30 seconds. Accept and expiry both lock the offer row, so only one can win. A late accept is refused and changes nothing.
5. An order with no available rider keeps waiting. If nobody suitable is nearby, it is tried again 5 seconds later, so it doesn't block the orders behind it. A freed slot makes every waiting order due at once. An order whose offer expired keeps its place in line.

The database backs this up with its own rules, so a bug in the code causes an error instead of a double assignment.

## Data model

| Table | Holds | Columns |
|---|---|---|
| `users` | Logins, roles and names | Below |
| `restaurants` | Location and expected cooking time | Below |
| `menu_items` | What each restaurant sells, with prices | Below |
| `riders` | Capacity and slots in use | Below |
| `orders` | Status, items, total, assigned rider | Below |
| `offers` | Which rider was offered which order, and the result | Below |
| `payments` | Webhook events already handled | Below |
| `dispatch_jobs` | Orders waiting for a rider | Below |
| `order_events` | The timeline of each order | Below |
| `rider_positions` | Latest position per rider, used only while Redis is down | Below |

### `orders`

| Column | Type | Purpose |
|---|---|---|
| `id` | uuid, primary key | Can't be guessed |
| `customer_id` | uuid | Who can view and track the order |
| `restaurant_id` | uuid | Who can accept it, and the pickup point |
| `rider_id` | uuid, nullable | Set when a rider accepts, cleared if an admin releases the order |
| `status` | text | One of the six states |
| `items` | jsonb | Copy of each item's name, price and quantity when ordered |
| `total` | numeric(10,2) | Rupees, calculated by the server from menu prices |
| `dropoff_lat`, `dropoff_lng` | double precision | Used for the ETA |
| `idempotency_key` | text, nullable | Recognises a repeated request |
| `request_hash` | text | Detects one key used for two different orders |
| `created_at` | timestamptz | Starts the 15-minute payment limit |
| `paid_at` | timestamptz, nullable | Set when payment succeeds |
| `promised_at` | timestamptz, nullable | The first ETA, saved when payment succeeds and never changed |
| `ready_at` | timestamptz, nullable | The order's place in line, which never changes |

Database rules:

- `customer_id` and `idempotency_key` together are unique.
- Every status except `PLACED` and `CANCELLED` requires `paid_at`.
- `PICKED_UP` and `DELIVERED` require `rider_id`.

An order stays `READY` while its rider is on the way to the restaurant. A filled `rider_id` shows that it is assigned.

### `riders`

| Column | Type | Purpose |
|---|---|---|
| `id` | uuid, primary key | Same as the rider's `users` ID |
| `capacity` | integer | Most orders the rider can hold |
| `slots_in_use` | integer, starts at 0 | Pending offers plus undelivered orders |

Database rule: `slots_in_use` stays between 0 and `capacity`.

### `offers`

| Column | Type | Purpose |
|---|---|---|
| `id` | uuid, primary key | `offer_id` in the API |
| `order_id` | uuid | The order offered |
| `rider_id` | uuid | The rider it was offered to |
| `status` | text | `PENDING`, `ACCEPTED`, `EXPIRED`, `RELEASED` or `CANCELLED` |
| `offered_at` | timestamptz | When the offer was made |
| `expires_at` | timestamptz | 30 seconds after `offered_at` |
| `closed_at` | timestamptz, nullable | When it was accepted or otherwise ended |

Database rule: an order can have only one offer that is `PENDING` or `ACCEPTED`. This is a partial unique index on `order_id`, so past offers can stay in the table.

### `menu_items`

| Column | Type | Purpose |
|---|---|---|
| `id` | uuid, primary key | What an order request sends |
| `restaurant_id` | uuid | The restaurant that sells it |
| `name` | text | Shown on the menu and copied into the order |
| `price` | numeric(10,2) | Rupees, used by the server to calculate the total |
| `is_available` | boolean | Hides an item without deleting it |

Database rule: `price` is above 0.

Clients get item IDs from `GET /api/restaurants/:id/menu`. An order is rejected if any item is unavailable or belongs to another restaurant.

### `dispatch_jobs`

| Column | Type | Purpose |
|---|---|---|
| `order_id` | uuid, primary key | An order can't be queued twice |
| `waiting_since` | timestamptz | Copied from `ready_at`; the longest wait goes first |
| `next_try_at` | timestamptz | When to look for a rider again |

A row exists only while its order is waiting for a rider. Making an offer deletes the row. If the offer expires or an admin releases the order, the row returns with its original `waiting_since`. Each of these changes is saved in the same transaction as the offer.

### `payments`

| Column | Type | Purpose |
|---|---|---|
| `event_id` | text, primary key | The provider's ID, so a repeated event can't be saved twice |
| `order_id` | uuid | The order that was paid for |
| `amount` | numeric(10,2) | The amount the provider reports |
| `result` | text | `APPLIED`, `LATE`, `ALREADY_PAID` or `AMOUNT_MISMATCH` |
| `received_at` | timestamptz | When the event arrived |

Forged events, and events signed more than 5 minutes ago, are rejected and not saved. A repeated event gets a success reply and changes nothing. Every result except `APPLIED` alerts operations, because money may need refunding.

### `users`

| Column | Type | Purpose |
|---|---|---|
| `id` | uuid, primary key | Also used as the ID in `riders` and `restaurants` |
| `email` | text, unique | Login name |
| `password_hash` | text, nullable | Empty for test users, who get a token directly and can't log in with a password |
| `role` | text | `customer`, `restaurant`, `rider` or `admin` |
| `name` | text | Shown to customers and used in support answers |
| `home_lat`, `home_lng` | double precision, nullable | Drop-off point when an order doesn't include one |

### `restaurants`

| Column | Type | Purpose |
|---|---|---|
| `id` | uuid, primary key | Same as the restaurant's `users` ID |
| `lat`, `lng` | double precision | Pickup point, and where the rider search starts |
| `prep_minutes` | integer, 15 by default | Expected cooking time, used for the ETA and delay reasons |

### `order_events`

| Column | Type | Purpose |
|---|---|---|
| `id` | bigint, counts up | Keeps events in order |
| `order_id` | uuid | The order it belongs to |
| `type` | text | What happened, such as `PAID`, `READY` or `OFFERED` |
| `actor_id` | uuid, nullable | Who did it; empty means the system |
| `rider_id` | uuid, nullable | The rider involved, if any |
| `details` | jsonb | Extra facts, such as a cancellation reason |
| `created_at` | timestamptz | When it happened |

Rows are only added, never changed, and each is saved in the same transaction as the change it describes. Alerts for operations are events too.

Delay reasons come from this table. Our code compares each stage with its expected time and picks the biggest overrun. Gemini only puts that reason into words.

### `rider_positions`

| Column | Type | Purpose |
|---|---|---|
| `rider_id` | uuid, primary key | One row per rider, overwritten by each ping |
| `lat`, `lng` | double precision | The rider's position |
| `seen_at` | timestamptz | Positions older than 60 seconds are ignored |

This table is used only while Redis is down.

## Rider locations

100 riders pinging every 5 seconds make 20 writes per second. Each ping overwrites the rider's last position in Redis, so the data doesn't grow, and nothing is written to Postgres. A lost ping is replaced 5 seconds later.

## When something fails

| Failure | Response |
|---|---|
| A worker dies | Its unfinished changes roll back and another worker continues |
| The API dies before replying | The client retries, and the idempotency key prevents a second order |
| A webhook is repeated | It is ignored, by event ID |
| A rider goes silent before pickup | Operations is alerted, and an admin can release the order |
| A rider goes silent after pickup | Operations contacts the rider, who has the food |
| Redis is down | Positions go to `rider_positions` in Postgres and dispatch keeps the same rules. Rate limiting is off |
| Gemini is down | Support returns a plain status from the database |
| Postgres is down | New orders are refused |
| The VM is down | Everything stops until it restarts |

## Trade-offs

| Choice | Instead of | Reason | Cost |
|---|---|---|---|
| Go | Python with FastAPI, Rust | Uses every CPU core from one process, handles many live connections, and is easier to learn than Rust | More code to write than Python |
| Huma for requests and `/docs` | A hand-written OpenAPI file | The docs come from the code, so they stay in step with it | One more library to depend on |
| One codebase | Microservices | Small app, one developer | The parts can't be deployed separately |
| Queue in Postgres | Kafka | The order and its job are saved together | Adds load to the main database |
| Postgres | MongoDB, DynamoDB | Transactions, row locks and uniqueness rules | Fixed columns, so changes need migrations |
| Stored `slots_in_use` | Counting offers each time | The database can enforce capacity | Every path that frees a slot must update it exactly once |
| Prices from our menu | Prices in the request | A customer can't choose their own price | Clients must look up item IDs first |
| One VM | Several machines | Simple, and long connections suit it | One point of failure |
| Fixed number of copies | Autoscaling | On one VM the bill is the same either way | Spare capacity sits idle at quiet times |

## Not decided yet

- How to switch safely if only one API copy loses Redis
