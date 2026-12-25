# Architecture

> Status, 25 Dec 2026: live on Google Cloud at https://34.93.207.63.sslip.io. The bare link opens a demo page, and `/docs` has the API. [README.md](README.md) covers setup, test logins and feature status.

Tomato Live takes food orders, finds a rider for each one once the food is ready, and shows the customer where the rider is. Three rules must always hold:

- an order never goes to two riders
- a rider never holds more orders than their capacity
- the customer sees live rider movement and an ETA

**Contents:** [Overview](#overview) · [Where the code is](#where-the-code-is) · [Life of an order](#life-of-an-order) · [How dispatch stays safe](#how-dispatch-stays-safe) · [Data model](#data-model) · [Rider locations](#rider-locations) · [Live tracking and ETA](#live-tracking-and-eta) · [Demo page](#demo-page) · [AI support](#ai-support) · [When something fails](#when-something-fails) · [On Google Cloud](#on-google-cloud) · [Load tests](#load-tests) · [If Tomato grew](#if-tomato-grew) · [Trade-offs](#trade-offs)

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
    subgraph API["3. The API (Go), 2 copies: one can carry the load, the other is the spare"]
      direction TB
      CHECK["Entry check<br/>Who are you? Are you allowed?<br/>Are you sending too many requests?"]
      PMT["Payments<br/>checks that the message is genuine<br/>and ignores repeats"]
      ORD["Orders and menus<br/>shows menus, creates each order only<br/>once and allows only valid status changes"]
      LOC["Locations<br/>receives where each rider is"]
      OFF["Offers<br/>shows riders their offers<br/>and handles accepting them"]
      TRK["Live tracking<br/>shows the customer where the rider is<br/>and when to expect the food"]
      SUP["AI support<br/>answers questions using<br/>real order data"]
    end
    WORK["4. Dispatch workers, 2 copies:<br/>one can carry the load, the other is the spare<br/>They find a rider for each ready order,<br/>starting with the one waiting longest"]
    REDIS["5. Fast, short-lived data (Redis)<br/>where riders are now, live updates<br/>and request counts"]
    MON["7. Monitoring (Prometheus, Grafana)<br/>charts of speed, waiting times<br/>and server load"]
  end

  PG["6. Permanent records (Postgres)<br/>users, menus, orders, payments, riders, offers,<br/>orders waiting for a rider<br/>and the history of each order"]
  GEM["Gemini<br/>writes the support answers<br/>(DeepSeek on Hive is the backup)"]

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
| Gemini | Writes support answers from order data we look up. DeepSeek on Hive is the backup |
| Prometheus and Grafana | Metrics and charts |

The API and the workers are one Go program, started in different modes as separate processes. Everything except Cloud SQL, Gemini and Hive runs in Docker on one Compute Engine VM in Mumbai.

We run 2 API copies and 2 workers. A single Go process can already use every CPU core, so the second copy is there in case the first one dies. The load tests support this: we killed one copy during the busiest test, and the other carried the load alone until it was back.

## Where the code is

`cmd/` holds the programs you can run. All application logic is in `internal/`, one folder per part.

| Folder | What it does |
|---|---|
| `cmd/tomato` | Starts the backend as `api`, `worker` or `migrate` |
| `cmd/simulate` | Simulator and load test |
| `internal/dispatch` | Offers, accepting, releasing and the worker |
| `internal/orders`, `internal/payments` | Order states and the payment webhook |
| `internal/locations`, `internal/tracking` | Rider positions and live updates |
| `internal/progress`, `internal/eta` | Where an order is now and when it should arrive. Tracking, payments and support all use these, so they can't disagree |
| `internal/support` | AI answers, delay reasons and the operations endpoints |
| `internal/demo` | The demo page at `/` |
| `internal/auth`, `internal/ratelimit` | Login, roles and request limits |
| `internal/web`, `internal/db`, `internal/config`, `internal/events`, `internal/live`, `internal/metrics` | Shared plumbing |
| `internal/actors`, `internal/testkit` | Test users and test helpers |
| `deploy`, `infra` | Release script, Caddy and Grafana settings, and the Google Cloud setup in Terraform |

## Life of an order

```mermaid
flowchart TB
  PLACED["Customer places an order (PLACED)<br/>The restaurant can't see it yet"] --> PAID{"Paid the right amount<br/>within 15 minutes?"}
  PAID -->|"no"| CANCEL["The order is cancelled<br/>If payment comes later, the team refunds it"]
  PAID -->|"yes"| COOK["We save the promised delivery time<br/>The restaurant accepts the order<br/>and cooks the food"]
  COOK --> READY["The food is ready (READY)"] --> WAITING["The order waits for a rider<br/>It is never dropped"]
  WAITING --> CLAIM["A dispatch worker looks up the order<br/>that has waited longest"]
  CLAIM --> NEAR["Find the nearest riders who sent<br/>a location in the last 60 seconds<br/>We search within 3 km at first,<br/>then wider as the wait grows, up to 10 km"]
  NEAR --> FOUND{"Is there a rider with room?<br/>Riders who already missed<br/>this order are asked last"}

  FOUND -->|"no: try again in 5 seconds<br/>and move on to the next order"| WAITING
  FOUND -->|"yes"| RES["Lock the order and check it again,<br/>so no other worker can take it too<br/>Offer it to that rider and hold a place<br/>so they can't go over their limit"]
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

The payment webhook's `X-Signature` header can hold several `v1` signatures. One correct signature is enough. A payment provider that is changing its secret signs with both the old and the new secret.

When payment succeeds, the first ETA is saved as `promised_at` and never changes. An order is late once its current ETA, or its actual delivery, is more than a minute past that time.

## How dispatch stays safe

1. When an order becomes `READY`, its dispatch job is saved in the same transaction, so neither can exist without the other.
2. A worker takes the order that has waited longest and asks Redis for the nearest riders seen in the last 60 seconds. It holds no locks during the search, so a slow search can't block an accept or a cancellation. The search starts within 3 km of the restaurant and grows by 1 km for every 15 seconds the order waits, up to 10 km. Riders who already let an offer for this order expire are asked last, after the others in range. A rider who is released from the order is never offered it again.
3. The worker then opens one short transaction. In it, the worker locks the order, checks that it still needs a rider, checks the rider's capacity, reserves a slot, and saves the offer. If the search result was out of date, the worst case is one wasted try. A pending offer uses a slot, so a rider who accepts in time always has room.
4. The rider has 30 seconds. Accept and expiry both lock the offer row, so only one can win. A late accept is refused and changes nothing.
5. An order with no available rider keeps waiting. If nobody suitable is nearby, it is tried again 5 seconds later, so it doesn't block the orders behind it. A freed slot makes every waiting order due at once. An order whose offer expired keeps its place in line.

Workers sleep until there is work to do. When an order starts waiting or a slot frees up, Postgres wakes them with `LISTEN/NOTIFY`. They also check every 5 seconds, in case a wake-up was lost.

A worker handles waiting orders in passes, longest wait first. Orders woken during a pass wait for the next one. Without this, frequent wake-ups would keep restarting the line, and orders at the back might never get a turn.

Every change locks the order first, then its offer, then the rider. Because every change takes the locks in the same order, two changes can't end up waiting for each other forever.

The database backs this up with its own rules, so a bug in the code causes an error instead of a double assignment.

Every 30 seconds, each worker also checks the result. One query looks for broken rules: orders with two live offers, riders over capacity, wrong slot counts, unpaid orders that moved, ready orders that nobody is handling, and offers that are long overdue. The count is on the Grafana dashboard and must always be 0. A broken rule is also written to the log. Nothing is repaired automatically. A person should see what happened first.

## Data model

| Table | Holds |
|---|---|
| `users` | Logins, roles and names |
| `restaurants` | Location and expected cooking time |
| `menu_items` | What each restaurant sells, with prices |
| `riders` | Capacity and slots in use |
| `orders` | Status, items, total, assigned rider |
| `offers` | Which rider was offered which order, and the result |
| `payments` | Webhook events already handled |
| `dispatch_jobs` | Orders waiting for a rider |
| `order_events` | The timeline of each order |
| `rider_positions` | Latest position per rider, used only while Redis is down |

```mermaid
erDiagram
  users ||--o| riders : "is a"
  users ||--o| restaurants : "is a"
  restaurants ||--o{ menu_items : sells
  users ||--o{ orders : places
  restaurants ||--o{ orders : cooks
  riders |o--o{ orders : delivers
  orders ||--o| dispatch_jobs : "waits as"
  orders ||--o{ offers : "is offered in"
  riders ||--o{ offers : receives
  orders ||--o{ payments : "is paid by"
  orders ||--o{ order_events : "has a timeline of"
  riders ||--o| rider_positions : "is at"
```

### `orders`

| Column | Type | Purpose |
|---|---|---|
| `id` | uuid, primary key | Can't be guessed |
| `customer_id` | uuid | Who can view and track the order |
| `restaurant_id` | uuid | Who can accept it, and the pickup point |
| `rider_id` | uuid, nullable | Set when a rider accepts, cleared if an admin releases the order |
| `status` | text | One of the six states |
| `items` | jsonb | Copy of each item's name, price and quantity when ordered |
| `total` | numeric(10,2) | Rupees. The server calculates it from the menu prices, or from the sent price for a dish without a menu ID |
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

Clients read item IDs from `GET /api/restaurants/:id/menu`. The server always uses our price for those items, even if the request sends a different one. A dish without a menu ID needs a name and a price in the request. The server rejects an order if any item is sold out, or if an item has neither a known ID nor a name and price.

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

Dispatch reads positions from Redis and from `rider_positions`, and uses the newer one for each rider. It needs no switch between them, even if only one API copy loses Redis.

## Live tracking and ETA

`GET /api/orders/:id/track` uses Server-Sent Events: the response stays open and the server keeps adding to it. When an order or a rider's position changes, Redis tells every API copy. The message only says that something changed. The API then reads the current state and sends that, so a lost or repeated message can't show the customer something wrong. Each stream also rereads the order every 10 seconds, or every 3 seconds while Redis is down.

Status changes are never skipped. If an order is picked up and delivered before the stream reads it again, the customer gets both updates, in order. Each update carries the number of the last status event. When a client reconnects, it sends that number in the `Last-Event-ID` header (browsers do this on their own), and the server first sends the status changes it missed. Positions are not replayed, since only the latest one matters. Each stream also gets its own random reconnect delay, between 0.5 and 3 seconds, so customers don't all return at the same moment after a restart.

The ETA is the cooking time left, plus the expected wait for a rider, plus the ride. The ride is the straight-line distance times 1.3, at 20 km/h. If more orders are waiting than online riders have room for, the expected wait grows with the queue. An order counts as late once its ETA is more than a minute past the promised time.

## Demo page

The page at `/` is plain HTML, CSS and JavaScript, in `internal/demo`. The Go program contains the files and serves them, so there is no build step and no second server. The page uses the same public API as any other client. Each visit creates its own customer, restaurant and riders with `POST /api/eval/actors`, in a random city, so visitors rarely get each other's riders. If that endpoint is turned off, the page can't start an order.

The browser's built-in client for live streams can't send a login token, so the page reads the tracking stream itself. After a disconnect, it sends `Last-Event-ID`, as any other client does. The street images come from OpenStreetMap. If they don't load, the pins still show on a plain background.

## AI support

`POST /api/support/ask` lets Gemini look up one order through two functions in our code: its status and its delay reason. Neither accepts an order ID, so a question can't reach someone else's order. The status, ETA and delay reason in the reply always come from the database, and Gemini writes only the `answer` text.

Before that text is sent, our code checks it. If it names a status the order doesn't have, or a number we didn't supply, the customer gets a plain answer built from the database. The check is strict on purpose, so it sometimes rejects a correct answer.

If Gemini fails, runs out of its free limit, or gives an answer that fails our check, the question goes to DeepSeek. A company called Hive runs that model. Our code runs both lookups itself and sends the results with the question, because Hive doesn't document function calling for this model. The same check applies to its answer. When Hive is set up, Gemini gets 4 of the 8 seconds and Hive gets the rest. If neither gives a usable answer, the customer gets the plain one from the database. Without a Hive key, Gemini has the full 8 seconds and there is no backup.

## When something fails

| Failure | Response |
|---|---|
| A worker dies | Its unfinished changes roll back and another worker continues |
| A worker freezes while holding a lock | Postgres ends its transaction after 10 seconds, and the other workers continue |
| The API dies before replying | The client retries, and the idempotency key prevents a second order |
| A webhook is repeated | It is ignored, by event ID |
| A rider goes silent before pickup | Operations is alerted, and an admin can release the order |
| A rider goes silent after pickup | Operations contacts the rider, who has the food |
| Redis is down | Positions go to `rider_positions` in Postgres and dispatch keeps the same rules. Rate limiting is off |
| Gemini and Hive are both down | Support returns a plain status from the database |
| Postgres is down | New orders are refused |
| The VM is down | Everything stops until it restarts |

The API writes one log line per request, with the path, status, and time taken. Successful location pings, offer checks, and health checks are left out, because they repeat every few seconds and would bury everything else.

## On Google Cloud

`infra/` describes the server in Terraform, which creates it from text files: the network, one VM, the Postgres database, a budget alert and an uptime check. The database has no public address. Only ports 80 and 443 are open to the internet. SSH goes through Google's login.

`deploy/deploy.sh` builds the image on the laptop, copies it to the VM and starts it. Each release keeps its own folder on the VM, so going back to an earlier one takes a single command. Database changes are not undone, so a migration should only add things.

Docker starts with the VM and brings the containers back, so after a reboot nobody has to start anything. The web address comes from sslip.io, a free service that turns an IP address into a name. That lets Caddy get a normal HTTPS certificate without us buying a domain. If sslip.io goes down, the address stops working.

## Load tests

We measured on 24 Dec 2026 against the live server, using `cmd/simulate` on a laptop. The server has 2 CPUs and 8 GB of memory. The database has 1 CPU and 3.75 GB. Times include the internet trip, about 30 ms. Under normal load, the server alone answers 95% of pings within 5 ms, and 95% of new orders and accepts within 10 ms.

In the shortage test, deliveries take 50 seconds. Orders arrive faster than riders can take them, so a long queue builds up. During that test we killed one worker, then one API copy, then Redis, and started each again 20 to 30 seconds later.

| | Normal load | Rider shortage with failures |
|---|---:|---:|
| Orders in 2 minutes | 300 | 500 |
| Riders (capacity 2) | 100 | 80 |
| Orders delivered | 300 | 500 |
| Orders given to two riders | 0 | 0 |
| Riders over capacity | 0 | 0 |
| Late accepts that worked | 0 | 0 |
| Server errors (5xx) | 0 | 1 |
| Most orders waiting at once | 1 | 234 |
| `READY` to first offer, p95 | 0.02 s | 137 s, waiting for a free rider |
| Place an order, p95 | 43 ms | 53 ms |
| Accept an offer, p95 | 43 ms | 44 ms |
| Rider ping to customer update, p95 | 37 ms | 1.2 s |
| Average server CPU | 18% | 18% |

The one server error was a single rider ping, most likely at the moment we killed the API copy.

We also rebooted the server. It came back on its own 33 seconds after it went down. Going back to an earlier release took 11 seconds.

## If Tomato grew

The brief speaks of 50,000 orders a day, which is about 35 a minute on average. The shortage test placed 250 a minute at 18% CPU, so today's setup has room. We would change these things in this order:

| When | Change |
|---|---|
| One server is no longer safe enough | Several API servers behind a load balancer, and a Redis with a standby copy. The API copies already share nothing in memory, so they can run on different machines |
| Location pings use most of the Redis time | Collect pings for a moment and save them in one step. Only the latest position matters, so nothing is lost |
| One city becomes many | A separate setup per city. A rider in Pune never delivers in Delhi, so cities don't need to share a queue |
| The queue slows down the main database | Move the queue to its own service, such as NATS. This costs us saving the order and its job together, so it comes late |
| Arrival times are often wrong | Correct them with the real times of past trips |

## Trade-offs

| Choice | Instead of | Reason | Cost |
|---|---|---|---|
| Go | Python with FastAPI, Rust | Uses every CPU core from one process, handles many live connections, and is easier to learn than Rust | More code to write than Python |
| Huma for requests and `/docs` | A hand-written OpenAPI file | The docs come from the code, so they stay in step with it | One more library to depend on |
| One codebase | Microservices | Small app, one developer | The parts can't be deployed separately |
| Queue in Postgres | Kafka | The order and its job are saved together | Adds load to the main database |
| Postgres | MongoDB, DynamoDB | Transactions, row locks and uniqueness rules | Fixed columns, so changes need migrations |
| Stored `slots_in_use` | Counting offers each time | The database can enforce capacity | Every path that frees a slot must update it exactly once |
| Longest wait first | Closest of the 10 longest-waiting orders | Easy to explain and fair. In 6 paired load tests, the other rule cut the average wait by less than 5%, because a rider with two orders must finish the first one anyway | With riders who carry one order, the other rule would cut the wait by 11 to 22% |
| Our price for every item with a menu ID | The price in the request | A customer can't change the price of a menu item | Clients must look up item IDs first |
| Accept dishes that aren't on the menu, at their own price | Only menu items | The brief doesn't say what the contest's test orders contain | A customer can set the price of any dish sent without a menu ID. A real shop would turn this off |
| Plain HTML, CSS and JavaScript for the demo page | Next.js or React | One screen, no build step, nothing extra to run | A bigger site would be harder to manage this way |
| One VM | Several machines | Simple, and long connections suit it | One point of failure |
| Fixed number of copies | Autoscaling | On one VM the bill is the same either way | Spare capacity sits idle at quiet times |
| sslip.io name | Buying a domain | Free, and a normal certificate works | Depends on someone else's DNS service |
| Building the image on the laptop | Building on the VM | The live service keeps its CPU | A release needs the laptop |
