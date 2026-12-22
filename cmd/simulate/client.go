package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

const (
	requestTimeout = 15 * time.Second
	giveUpAfter    = time.Minute // of failing again and again
)

type client struct {
	url    string
	http   *http.Client
	ledger *ledger
}

type request struct {
	action, method, path, token string // action is the name in the report
	body                        []byte
	headers                     map[string]string
}

func newClient(url string, l *ledger) *client {
	// By default Go keeps only 2 idle connections per server. Hundreds of users
	// would then open a new one for almost every request, and we would mostly
	// measure that.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 0 // no limit
	transport.MaxIdleConnsPerHost = 1000
	return &client{url: url, http: &http.Client{Transport: transport}, ledger: l}
}

func (c *client) close() { c.http.CloseIdleConnections() }

func (c *client) do(ctx context.Context, r request) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, c.url+r.path, bytes.NewReader(r.body))
	if err != nil {
		return nil, err
	}
	if len(r.body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	for name, value := range r.headers {
		req.Header.Set(name, value)
	}
	return c.http.Do(req)
}

// once sends a request one time. Status 0 means there was no complete reply.
func (c *client) once(ctx context.Context, r request) (status int, reply []byte) {
	tryCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	start := time.Now()
	res, err := c.do(tryCtx, r)
	if err == nil {
		defer res.Body.Close()
		status = res.StatusCode
		reply, err = io.ReadAll(io.LimitReader(res.Body, 4<<20))
	}
	if ctx.Err() != nil {
		return 0, nil // the simulation is ending; not the server's fault
	}
	if err != nil {
		c.ledger.failed(r.action, "no reply")
		return 0, nil
	}
	c.ledger.took(r.action, time.Since(start))
	c.ledger.count("requests", 1)
	if status >= 500 || status == http.StatusTooManyRequests {
		c.ledger.failed(r.action, http.StatusText(status))
	}
	if status >= 500 {
		c.ledger.count("5xx", 1)
	}
	return status, reply
}

// send repeats a request until the server gives a clear answer, as a real app
// would. repeated is true if an earlier try may already have been processed.
func (c *client) send(ctx context.Context, r request) (status int, reply []byte, repeated bool) {
	start, pause := time.Now(), 250*time.Millisecond
	for {
		status, reply = c.once(ctx, r)
		if !unclear(status) {
			return status, reply, repeated
		}
		if status != http.StatusTooManyRequests {
			repeated = true
		}
		if time.Since(start) > giveUpAfter || !wait(ctx, pause) {
			return status, reply, repeated
		}
		pause = min(2*pause, 2*time.Second)
	}
}

// move changes an order's status and returns the reply's status code. If a
// repeated request gets 409, the first try did work and only its reply was
// lost, so that counts as 200.
func (c *client) move(ctx context.Context, o *order, token, to string) int {
	r := request{action: "status " + to, method: "POST", path: "/api/orders/" + o.id + "/status",
		token: token, body: toJSON(map[string]string{"status": to})}
	status, reply, repeated := c.send(ctx, r)
	if repeated && status == http.StatusConflict {
		return http.StatusOK
	}
	if !ok(status) {
		c.ledger.unexpected(ctx, r.action, status, reply)
	}
	return status
}

// unclear is true when we can't know whether the server did what we asked.
func unclear(status int) bool {
	return status == 0 || status == http.StatusTooManyRequests || status >= 500
}

func ok(status int) bool { return status >= 200 && status < 300 }

func toJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err) // only our own simple values are passed in
	}
	return raw
}
