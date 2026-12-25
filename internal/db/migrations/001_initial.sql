CREATE TABLE users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email         text NOT NULL UNIQUE,
    password_hash text,                       -- empty for test users: they get a token directly
    role          text NOT NULL CHECK (role IN ('customer', 'restaurant', 'rider', 'admin')),
    name          text NOT NULL,
    home_lat      double precision CHECK (home_lat BETWEEN -85 AND 85),
    home_lng      double precision CHECK (home_lng BETWEEN -180 AND 180)
);

CREATE TABLE restaurants (
    id           uuid PRIMARY KEY REFERENCES users (id),
    lat          double precision NOT NULL CHECK (lat BETWEEN -85 AND 85),
    lng          double precision NOT NULL CHECK (lng BETWEEN -180 AND 180),
    prep_minutes integer NOT NULL DEFAULT 15 CHECK (prep_minutes > 0)
);

CREATE TABLE menu_items (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    restaurant_id uuid NOT NULL REFERENCES restaurants (id),
    name          text NOT NULL,
    price         numeric(10, 2) NOT NULL CHECK (price > 0),
    is_available  boolean NOT NULL DEFAULT true
);
CREATE INDEX menu_items_restaurant ON menu_items (restaurant_id);

CREATE TABLE riders (
    id           uuid PRIMARY KEY REFERENCES users (id),
    capacity     integer NOT NULL CHECK (capacity > 0),
    slots_in_use integer NOT NULL DEFAULT 0,  -- pending offers + undelivered orders
    CONSTRAINT rider_within_capacity CHECK (slots_in_use BETWEEN 0 AND capacity)
);

CREATE TABLE orders (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id     uuid NOT NULL REFERENCES users (id),
    restaurant_id   uuid NOT NULL REFERENCES restaurants (id),
    rider_id        uuid REFERENCES riders (id),
    status          text NOT NULL DEFAULT 'PLACED'
        CHECK (status IN ('PLACED', 'ACCEPTED', 'READY', 'PICKED_UP', 'DELIVERED', 'CANCELLED')),
    items           jsonb NOT NULL,           -- copy of name, price and quantity when ordered
    total           numeric(10, 2) NOT NULL CHECK (total > 0),
    dropoff_lat     double precision NOT NULL CHECK (dropoff_lat BETWEEN -85 AND 85),
    dropoff_lng     double precision NOT NULL CHECK (dropoff_lng BETWEEN -180 AND 180),
    idempotency_key text,
    request_hash    text NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    paid_at         timestamptz,
    promised_at     timestamptz,
    ready_at        timestamptz,
    CONSTRAINT one_order_per_key UNIQUE (customer_id, idempotency_key),
    CONSTRAINT paid_before_accepted CHECK (status IN ('PLACED', 'CANCELLED') OR paid_at IS NOT NULL),
    CONSTRAINT rider_before_pickup CHECK (status NOT IN ('PICKED_UP', 'DELIVERED') OR rider_id IS NOT NULL)
);
CREATE INDEX orders_customer ON orders (customer_id, created_at DESC);
CREATE INDEX orders_unpaid ON orders (created_at) WHERE status = 'PLACED' AND paid_at IS NULL;
CREATE INDEX orders_with_rider ON orders (rider_id) WHERE status IN ('READY', 'PICKED_UP');

CREATE TABLE offers (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id   uuid NOT NULL REFERENCES orders (id),
    rider_id   uuid NOT NULL REFERENCES riders (id),
    status     text NOT NULL DEFAULT 'PENDING'
        CHECK (status IN ('PENDING', 'ACCEPTED', 'EXPIRED', 'RELEASED', 'CANCELLED')),
    offered_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    closed_at  timestamptz
);
-- The rule that makes a double assignment impossible: one live offer per order.
CREATE UNIQUE INDEX one_live_offer_per_order ON offers (order_id) WHERE status IN ('PENDING', 'ACCEPTED');
CREATE INDEX offers_by_order ON offers (order_id);
CREATE INDEX offers_expiring ON offers (expires_at) WHERE status = 'PENDING';
CREATE INDEX offers_pending_by_rider ON offers (rider_id) WHERE status = 'PENDING';

CREATE TABLE dispatch_jobs (
    order_id      uuid PRIMARY KEY REFERENCES orders (id),
    waiting_since timestamptz NOT NULL,       -- copied from orders.ready_at; longest wait goes first
    next_try_at   timestamptz NOT NULL
);
CREATE INDEX dispatch_jobs_line ON dispatch_jobs (waiting_since);

CREATE TABLE payments (
    event_id    text PRIMARY KEY,
    order_id    uuid NOT NULL REFERENCES orders (id),
    amount      numeric(10, 2) NOT NULL,
    result      text NOT NULL CHECK (result IN ('APPLIED', 'LATE', 'ALREADY_PAID', 'AMOUNT_MISMATCH')),
    received_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE order_events (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    order_id   uuid NOT NULL REFERENCES orders (id),
    type       text NOT NULL,
    actor_id   uuid REFERENCES users (id),    -- empty means the system did it
    rider_id   uuid REFERENCES riders (id),
    details    jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX order_events_by_order ON order_events (order_id, id);
CREATE INDEX order_events_alerts ON order_events (id) WHERE type LIKE 'ALERT\_%';

CREATE TABLE rider_positions (                -- used only while Redis is down
    rider_id uuid PRIMARY KEY REFERENCES riders (id),
    lat      double precision NOT NULL,
    lng      double precision NOT NULL,
    seen_at  timestamptz NOT NULL
);
CREATE INDEX rider_positions_seen ON rider_positions (seen_at);
