# Tomato Live

A backend for food-order dispatch and live rider tracking, built for Round 2 of the India AI Open (Software Engineer Backend, Build level).

When food is ready, Tomato Live offers the order to the nearest available rider. If the rider doesn't accept within 30 seconds, it moves to the next one. An order never goes to two riders, a rider never goes over capacity, and the customer follows the rider live with an ETA.

> **Status, 22 Dec 2026:** in design. There is no code to run and no live link yet.

[ARCHITECTURE.md](ARCHITECTURE.md) has the diagrams, data model and trade-offs.

## Stack

Go, Postgres, Redis, Caddy, Gemini, Prometheus and Grafana, running in Docker on Google Cloud. The API uses Go's standard HTTP server with [Huma](https://huma.rocks). Huma checks incoming requests and generates the `/docs` page from the code.

## Features

| Feature | Status |
|---|---|
| Login with four roles: customer, restaurant, rider, admin | Planned |
| Order states, with illegal moves rejected and no duplicate orders | Planned |
| Rider location pings and offline detection after 60 seconds | Planned |
| Dispatch to the nearest rider, with a 30-second offer | Planned |
| Live tracking and ETA | Planned |
| Signed payment webhook | Planned |
| AI support answers from real order data | Planned |
| Dispatch race tests | Planned |
| Simulator with 200 orders and 100 riders | Planned |
| Bonus: rate limiting, two-order batching, surge-aware dispatch | Planned after the features above |

## API

These are the planned endpoints. Interactive docs will be at `/docs`.

| Endpoint | Purpose |
|---|---|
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
| `POST /api/eval/actors` | Create test users, only when enabled |

## Setup

Setup steps, configuration and test logins will be added with the first running version.
