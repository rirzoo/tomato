package locations

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/web"
)

type pingInput struct {
	ID   string `path:"id" format:"uuid" minLength:"36" maxLength:"36" doc:"The rider's own ID"`
	Body eta.Point
}

type pingOutput struct {
	Body struct {
		OK bool `json:"ok" example:"true"`
	}
}

func Register(api huma.API, store *Store) {
	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "rider-location", Method: http.MethodPost, Path: "/api/riders/{id}/location",
		Summary: "Send my current position", Tags: []string{"Riders"},
		Description: "Riders call this about every 5 seconds. Each call replaces the previous position. " +
			"A rider who sends nothing for 60 seconds is offline and gets no new offers.",
		Errors: []int{http.StatusUnprocessableEntity},
	}, auth.Rider), func(ctx context.Context, in *pingInput) (*pingOutput, error) {
		// The token already proves who the rider is, so no database lookup is needed.
		if auth.From(ctx).ID != in.ID {
			return nil, web.Fail(http.StatusForbidden, "forbidden", "You can only send your own position.")
		}
		if err := store.Save(ctx, in.ID, in.Body); err != nil {
			return nil, err
		}
		out := &pingOutput{}
		out.Body.OK = true
		return out, nil
	})
}
