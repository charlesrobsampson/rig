package daemon

import (
	"context"
	"encoding/json"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/psview"
	"github.com/charlesrobsampson/rig/internal/registry"
)

// RegisterPsHandler answers docker.ps with the containers of this vessel (d is scoped
// to its home), joined with the tickets' state.
func RegisterPsHandler(s *Server, r *registry.Registry, d docker.Docker, vessel string, now func() time.Time) {
	s.Handle(api.MethodDockerPs, func(ctx context.Context, _ json.RawMessage) (any, error) {
		tickets, err := r.List()
		if err != nil {
			return nil, err
		}
		rows, err := psview.Build(ctx, d, vessel, tickets, now())
		if err != nil {
			return nil, &api.Error{Code: api.CodeUnavailable, Message: err.Error()}
		}
		return api.PsResult{Vessel: vessel, Containers: rows}, nil
	})
}
