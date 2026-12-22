package auth_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/testkit"
)

func TestLoginAndRoles(t *testing.T) {
	k := testkit.New(t, "auth", 10)
	admin, customer := k.Admin(), k.Customer()
	hash, err := auth.HashPassword("right")
	if err != nil {
		t.Fatal(err)
	}
	k.Exec(`UPDATE users SET email = 'boss@test', password_hash = $1 WHERE id = $2`, hash, admin)
	k.Exec(`UPDATE users SET email = 'nopassword@test' WHERE id = $1`, customer)

	server := k.Server(func(api huma.API) {
		auth.Register(api, k.Pool, testkit.Secret)
		huma.Register(api, auth.Only(huma.Operation{OperationID: "x", Method: "GET", Path: "/admin"}, auth.Admin),
			func(ctx context.Context, _ *struct{}) (*struct{ Body string }, error) {
				return &struct{ Body string }{auth.From(ctx).ID}, nil
			})
	})

	login := func(email, password string) (int, map[string]any) {
		return k.Call(server, "POST", "/api/auth/login", "", map[string]string{"email": email, "password": password})
	}
	status, reply := login("Boss@test", "right")
	if status != 200 || reply["id"] != admin || reply["role"] != "admin" {
		t.Fatalf("login failed: %d %v", status, reply)
	}
	token := reply["token"].(string)

	for _, c := range [][2]string{{"boss@test", "wrong"}, {"nobody@test", "right"}, {"nopassword@test", "no such user"}} {
		if status, _ := login(c[0], c[1]); status != http.StatusUnauthorized {
			t.Errorf("login %v: want 401, got %d", c, status)
		}
	}
	for name, c := range map[string]struct {
		token string
		want  int
	}{
		"admin": {token, 200}, "no token": {"", 401}, "changed token": {token + "x", 401},
		"other role": {k.Token(customer, auth.Customer), 403},
	} {
		status, reply := k.Call(server, "GET", "/admin", c.token, nil)
		if status != c.want {
			t.Errorf("%s: want %d, got %d", name, c.want, status)
		}
		if status >= 400 {
			if e, _ := reply["error"].(map[string]any); e["code"] == "" || e["message"] == "" || e["details"] == nil {
				t.Errorf("%s: wrong error format: %v", name, reply)
			}
		}
	}
	if status, reply := k.Call(server, "GET", "/nowhere", "", nil); status != 404 || reply["error"] == nil {
		t.Errorf("unknown path: %d %v", status, reply)
	}
	if status, reply := k.Call(server, "POST", "/api/auth/login", "", "{oops"); status != 400 || reply["error"] == nil {
		t.Errorf("broken JSON: %d %v", status, reply)
	}
}
