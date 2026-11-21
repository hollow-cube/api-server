//go:generate go run ../../cmd/ox/main.go generate ./.Server

package v4Internal

import (
	"github.com/hollow-cube/api-server/internal/interaction"
	"github.com/hollow-cube/api-server/internal/playerdb"
	"go.uber.org/fx"
)

type ServerParams struct {
	fx.In

	PlayerStore  *playerdb.Store
	Interactions *interaction.Handler
}

type Server struct {
	playerStore  *playerdb.Store
	interactions *interaction.Handler
}

func NewServer(p ServerParams) (*Server, error) {
	return &Server{
		playerStore:  p.PlayerStore,
		interactions: p.Interactions,
	}, nil
}
