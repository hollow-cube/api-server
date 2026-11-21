//go:generate go run ../../cmd/ox/main.go generate ./.Server

package v1Public

import (
	"net/http"

	"github.com/hollow-cube/api-server/api/auth"
	"github.com/hollow-cube/api-server/config"
	sessiondb "github.com/hollow-cube/api-server/internal/db"
	"github.com/hollow-cube/api-server/internal/mapdb"
	"go.uber.org/fx"
)

type ServerParams struct {
	fx.In

	Conf         *config.Config
	MapStore     *mapdb.Store
	SessionStore *sessiondb.Queries
}

type Server struct {
	conf *config.Config

	mapStore     *mapdb.Store
	sessionStore *sessiondb.Queries
}

type AuthenticatedRequest struct {
	PlayerID string `header:"x-auth-user"`
}

func NewServer(p ServerParams) (*Server, error) {
	return &Server{
		conf:         p.Conf,
		mapStore:     p.MapStore,
		sessionStore: p.SessionStore,
	}, nil
}

func WithAuthContext(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = auth.SetFromHeaders(r)
		h.ServeHTTP(w, r)
	})
}

// WithDevCORS allows cross-origin requests from any origin in non-prod
// environments. Preflights are answered without invoking the wrapped handler,
// so no auth headers are required. In prod this is a no-op.
func (s *Server) WithDevCORS(h http.Handler) http.Handler {
	if s.conf.Env == "prod" {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}
