// Package config reads every setting from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

type Config struct {
	Addr        string // where the API listens
	MetricsAddr string // where Prometheus reads numbers; never exposed to the internet
	DatabaseURL string
	RedisAddr   string
	DBMaxConns  int

	JWTSecret     string
	WebhookSecret string
	DemoPassword  string // password of the demo logins; empty means no demo logins
	EvalActors    bool   // allows POST /api/eval/actors

	GeminiKey      string
	GeminiKeySpare string // used only if Google rejects the first key
	GeminiModel    string
	HiveKey        string // the backup AI, used when Gemini fails; empty turns it off
	HiveModel      string

	OfferTTL      time.Duration // how long a rider has to accept
	UnpaidTTL     time.Duration // when an unpaid order is cancelled
	RadiusStartKm float64
	RadiusStepKm  float64 // added for every RadiusStepEvery of waiting
	RadiusEvery   time.Duration
	RadiusMaxKm   float64

	RateLimit      int // requests per user per RateWindow
	LoginRateLimit int // login attempts per IP address per RateWindow
	RateWindow     time.Duration
}

// Load returns the settings, or an error naming the first one that is missing or invalid.
func Load() (Config, error) {
	var r reader
	c := Config{
		Addr:           r.text("ADDR", ":8000"),
		MetricsAddr:    r.text("METRICS_ADDR", ":9100"),
		DatabaseURL:    r.required("DATABASE_URL"),
		RedisAddr:      r.text("REDIS_ADDR", "redis:6379"),
		DBMaxConns:     r.number("DB_MAX_CONNS", 20),
		JWTSecret:      r.required("JWT_SECRET"),
		WebhookSecret:  r.required("WEBHOOK_SECRET"),
		DemoPassword:   r.text("DEMO_PASSWORD", ""),
		EvalActors:     r.text("EVAL_ACTORS_ENABLED", "false") == "true",
		GeminiKey:      r.text("GEMINI_API_KEY", ""),
		GeminiKeySpare: r.text("GEMINI_API_KEY_SPARE", ""),
		GeminiModel:    r.text("GEMINI_MODEL", "gemini-3.5-flash-lite"),
		HiveKey:        r.text("HIVE_API_KEY", ""),
		HiveModel:      r.text("HIVE_MODEL", "deepseek-ai/deepseek-v4.1-flash-1017"),
		OfferTTL:       r.duration("OFFER_TTL", 30*time.Second),
		UnpaidTTL:      r.duration("UNPAID_TTL", 15*time.Minute),
		RadiusStartKm:  r.decimal("RADIUS_START_KM", 3),
		RadiusStepKm:   r.decimal("RADIUS_STEP_KM", 1),
		RadiusEvery:    r.duration("RADIUS_STEP_EVERY", 15*time.Second),
		RadiusMaxKm:    r.decimal("RADIUS_MAX_KM", 10),
		RateLimit:      r.number("RATE_LIMIT", 300),
		LoginRateLimit: r.number("LOGIN_RATE_LIMIT", 20),
		RateWindow:     r.duration("RATE_WINDOW", 10*time.Second),
	}
	if r.err == nil && len(c.JWTSecret) < 32 {
		r.err = fmt.Errorf("JWT_SECRET must be at least 32 characters")
	}
	return c, r.err
}

// reader remembers the first problem, so Load can read as a plain list.
type reader struct{ err error }

func (r *reader) text(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func (r *reader) required(name string) string {
	v := os.Getenv(name)
	if v == "" && r.err == nil {
		r.err = fmt.Errorf("%s is not set", name)
	}
	return v
}

func (r *reader) number(name string, fallback int) int {
	return parse(r, name, fallback, strconv.Atoi)
}

func (r *reader) decimal(name string, fallback float64) float64 {
	return parse(r, name, fallback, func(s string) (float64, error) { return strconv.ParseFloat(s, 64) })
}

func (r *reader) duration(name string, fallback time.Duration) time.Duration {
	return parse(r, name, fallback, time.ParseDuration)
}

func parse[T int | float64 | time.Duration](r *reader, name string, fallback T, convert func(string) (T, error)) T {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	v, err := convert(raw)
	if (err != nil || v <= 0) && r.err == nil {
		r.err = fmt.Errorf("%s has an invalid value %q", name, raw)
	}
	return v
}
