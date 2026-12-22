// Package auth handles logins, tokens (JWT) and role checks.
package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/rirzoo/tomato/internal/web"
)

const (
	Customer   = "customer"
	Restaurant = "restaurant"
	Rider      = "rider"
	Admin      = "admin"
)

const tokenLife = 24 * time.Hour

// User is the person behind a request, taken from their token.
type User struct {
	ID   string
	Role string
}

type claims struct {
	Role string `json:"role"`
	jwt.RegisteredClaims
}

// NewToken signs a token. Nobody can change its ID or role without the secret.
func NewToken(secret string, u User) (string, error) {
	now := time.Now()
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		Role: u.Role,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   u.ID,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(tokenLife)),
		},
	}).SignedString([]byte(secret))
}

func readToken(secret, raw string) (User, error) {
	var c claims
	_, err := jwt.ParseWithClaims(raw, &c,
		func(*jwt.Token) (any, error) { return []byte(secret), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	return User{ID: c.Subject, Role: c.Role}, err
}

type userKey struct{}

// From returns the logged-in user. Only call it in endpoints wrapped by Only.
func From(ctx context.Context) User {
	u, _ := ctx.Value(userKey{}).(User)
	return u
}

// Only marks an endpoint as needing a login with one of these roles.
// With no roles, any logged-in user may call it.
func Only(op huma.Operation, roles ...string) huma.Operation {
	op.Security = []map[string][]string{{"token": {}}}
	op.Metadata = map[string]any{"roles": roles}
	op.Errors = append(op.Errors, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests)
	return op
}

// Middleware checks the token and role of every endpoint marked by Only,
// before its handler runs.
func Middleware(api huma.API, secret string) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		roles, protected := ctx.Operation().Metadata["roles"].([]string)
		if !protected {
			next(ctx)
			return
		}
		raw, isBearer := strings.CutPrefix(ctx.Header("Authorization"), "Bearer ")
		user, err := readToken(secret, raw)
		if !isBearer || err != nil {
			huma.WriteErr(api, ctx, http.StatusUnauthorized, "Log in first: the token is missing, invalid or expired.")
			return
		}
		if len(roles) > 0 && !slices.Contains(roles, user.Role) {
			huma.WriteErr(api, ctx, http.StatusForbidden, "Your role can't do this. It needs: "+strings.Join(roles, " or ")+".")
			return
		}
		next(huma.WithValue(ctx, userKey{}, user))
	}
}

func HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(hash), err
}

// Compared against when the email is unknown, so that a wrong email takes as
// long as a wrong password and doesn't reveal which emails exist.
var dummyHash, _ = HashPassword("no such user")

type loginInput struct {
	Body struct {
		Email    string `json:"email" minLength:"3" maxLength:"200" example:"customer@tomato.test"`
		Password string `json:"password" minLength:"1" maxLength:"72"`
	}
}

type loginOutput struct {
	Body struct {
		Token string `json:"token" doc:"Send it as: Authorization: Bearer <token>. Valid for 24 hours"`
		ID    string `json:"id"`
		Role  string `json:"role"`
	}
}

func Register(api huma.API, pool *pgxpool.Pool, secret string) {
	huma.Register(api, huma.Operation{
		OperationID: "login", Method: http.MethodPost, Path: "/api/auth/login",
		Summary: "Log in and get a token", Tags: []string{"Login"},
		Errors: []int{http.StatusUnauthorized, http.StatusTooManyRequests},
	}, func(ctx context.Context, in *loginInput) (*loginOutput, error) {
		var u User
		var hash *string
		err := pool.QueryRow(ctx, `SELECT id::text, role, password_hash FROM users WHERE email = lower($1)`,
			in.Body.Email).Scan(&u.ID, &u.Role, &hash)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if hash == nil { // unknown email, or a test user without a password
			hash = &dummyHash
			u = User{}
		}
		if bcrypt.CompareHashAndPassword([]byte(*hash), []byte(in.Body.Password)) != nil || u.ID == "" {
			return nil, web.Fail(http.StatusUnauthorized, "wrong_login", "The email or password is wrong.")
		}
		out := &loginOutput{}
		out.Body.ID, out.Body.Role = u.ID, u.Role
		out.Body.Token, err = NewToken(secret, u)
		return out, err
	})
}
