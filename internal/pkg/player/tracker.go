package player

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	playerService "github.com/hollow-cube/api-server/api/v2/intnl"
	"github.com/hollow-cube/api-server/internal/db"
	"github.com/hollow-cube/api-server/internal/pkg/natsutil"
	"github.com/hollow-cube/api-server/internal/pkg/posthog"
	"github.com/hollow-cube/api-server/pkg/kafkaModel"
	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

// Tracker keeps track of the currently online players and their sessions/presences.
type Tracker struct {
	queries   *db.Queries
	jetStream *natsutil.JetStreamWrapper
}

type TrackerParams struct {
	fx.In

	Queries   *db.Queries
	JetStream *natsutil.JetStreamWrapper
}

func NewTracker(p TrackerParams) (*Tracker, error) {
	err := p.JetStream.UpsertStream(context.Background(), jetstream.StreamConfig{
		Name:       "SESSIONS",
		Subjects:   []string{"session.>"},
		Retention:  jetstream.LimitsPolicy,
		Storage:    jetstream.FileStorage,
		MaxAge:     10 * time.Minute,
		Duplicates: 60 * time.Second,
	})
	if err != nil {
		return nil, err
	}

	err = p.JetStream.UpsertStream(context.Background(), jetstream.StreamConfig{
		Name:       "PLAYER_MANAGEMENT",
		Subjects:   []string{"player.>"},
		Retention:  jetstream.LimitsPolicy,
		Storage:    jetstream.FileStorage,
		MaxAge:     10 * time.Minute,
		Duplicates: 60 * time.Second,
	})
	if err != nil {
		return nil, err
	}

	return &Tracker{
		queries:   p.Queries,
		jetStream: p.JetStream,
	}, nil
}

func (t *Tracker) GetSession(ctx context.Context, playerId string) (*db.GetPlayerSessionRow, error) {
	s, err := t.queries.GetPlayerSession(ctx, playerId)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return s, err
}

func (t *Tracker) GetAllSessions(ctx context.Context) ([]*db.GetPlayerSessionRow, error) {
	rows, err := t.queries.ListPlayerSessions(ctx)
	if err != nil {
		return nil, err
	}
	sessions := make([]*db.GetPlayerSessionRow, len(rows))
	for i, row := range rows {
		sessions[i] = (*db.GetPlayerSessionRow)(row)
	}
	return sessions, nil
}

func (t *Tracker) CreateSession(
	ctx context.Context, proxyId string, serverId *string, pd *playerService.PlayerData,
	skinTexture, skinSignature string, connectedHost *string,
	playerIP string, protocolVersion int, version string,
) (*db.GetPlayerSessionRow, error) {
	isHidden, _ := pd.Settings[kafkaModel.SettingKey_Hidden].(bool)

	// Upsert the session into the table
	row, err := t.queries.UpsertPlayerSession(ctx, db.UpsertPlayerSessionParams{
		PlayerID:        pd.Id,
		ServerID:        serverId,
		ProxyID:         proxyId,
		Hidden:          isHidden,
		SkinTexture:     skinTexture,
		SkinSignature:   skinSignature,
		ProtocolVersion: int32(protocolVersion),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to record session: %w", err)
	}
	s := (*db.GetPlayerSessionRow)(row)

	go t.sendSessionUpdate(ctx, kafkaModel.SessionUpdateMessage{
		Action:   kafkaModel.Session_Create,
		PlayerId: s.PlayerID,
		Session: &kafkaModel.Session{
			PlayerId:        s.PlayerID,
			CreatedAt:       s.CreatedAt,
			ProxyId:         s.ProxyID,
			Hidden:          s.Hidden,
			Username:        s.Username,
			ProtocolVersion: int64(protocolVersion),
			Skin: kafkaModel.Skin{
				Texture:   s.SkinTexture,
				Signature: s.SkinSignature,
			},
		},
	})

	properties := posthog.NewProperties()

	var isHypercube bool
	if pd.HypercubeUntil != nil {
		isHypercube = pd.HypercubeUntil.After(time.Now())
	}

	if connectedHost != nil {
		properties.
			Set("$set", posthog.NewProperties().
				Set("username", s.Username).
				Set("last_host", *connectedHost).
				Set("last_protocol_version", version).
				Set("is_hypercube", isHypercube).
				Set("$ip", playerIP)).
			Set("$set_once", posthog.NewProperties().Set("initial_host", *connectedHost))
	} else {
		properties.Set("$set", posthog.NewProperties().
			Set("username", s.Username).
			Set("last_protocol_version", version).
			Set("is_hypercube", isHypercube).
			Set("$ip", playerIP))
	}

	posthog.Enqueue(posthog.Capture{
		Event:      "session_start",
		DistinctId: pd.Id,
		Properties: properties.
			Set("protocol_version", version).
			Set("$ip", playerIP),
	})

	return s, nil
}

// DeleteSession removes a player's session. A non-nil proxyId fences the delete on the proxy that
// still holds the session: a proxy the player has already left off must not delete the session they
// made on the one they moved to, since every backend kicks the player on a session delete.
func (t *Tracker) DeleteSession(ctx context.Context, playerId string, proxyId *string) (sessionLength int, err error) {
	createdAt, err := t.queries.DeletePlayerSession(ctx, playerId, proxyId)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil // Player session did not exist, or is held by another proxy.
	} else if err != nil {
		return 0, fmt.Errorf("failed to delete session: %w", err)
	}

	sessionLength = int(time.Since(createdAt).Milliseconds())
	go t.sendSessionUpdate(ctx, kafkaModel.SessionUpdateMessage{
		Action:   kafkaModel.Session_Delete,
		PlayerId: playerId,
	})
	posthog.Enqueue(posthog.Capture{
		Event:      "session_end",
		DistinctId: playerId,
		Properties: posthog.NewProperties().
			Set("length", sessionLength).
			Set("$geoip_disable", true),
	})

	return sessionLength, nil
}

func (t *Tracker) TransferSession(ctx context.Context, playerId string, newPresence *kafkaModel.Presence) (*db.GetPlayerSessionRow, bool, error) {
	if newPresence == nil || newPresence.Type == "" {
		panic("newPresence must not be nil") // Sanity, but would get us into a bad state if set.
	}

	s, err := t.GetSession(ctx, playerId)
	if err != nil {
		return nil, false, err
	} else if s == nil {
		return nil, false, nil // They don't have a session currently.
	}

	isFirstPresence := s.PType == nil
	if s.PType != nil {
		// Record old presence
		length := time.Since(*s.PStartTime).Milliseconds()
		posthog.Enqueue(posthog.Capture{
			Event:      "presence_end",
			DistinctId: playerId,
			Properties: posthog.NewProperties().
				Set("type", s.PType).
				Set("state", s.PState).
				Set("map_id", s.PMapID).
				Set("length", length).
				Set("$geoip_disable", true),
		})
	}

	s.ServerID = &newPresence.InstanceId
	s.PType = new(string(newPresence.Type))
	s.PState = &newPresence.State
	s.PInstanceID = &newPresence.InstanceId
	s.PMapID = &newPresence.MapId
	s.PStartTime = &newPresence.StartTime

	if err = t.UpdateSessionWithMetadata(ctx, s, map[string]interface{}{}); err != nil {
		return nil, false, err
	}

	posthog.Enqueue(posthog.Capture{
		Event:      "presence_start",
		DistinctId: playerId,
		Properties: posthog.NewProperties().
			Set("state", newPresence.State).
			Set("map_id", newPresence.MapId).
			Set("$geoip_disable", true),
	})

	return s, isFirstPresence, nil
}

func (t *Tracker) UpdateSessionWithMetadata(ctx context.Context, s *db.GetPlayerSessionRow, metadata map[string]interface{}) error {
	if s == nil {
		return fmt.Errorf("session must not be nil")
	}

	if _, err := t.queries.UpsertPlayerSession(ctx, db.UpsertPlayerSessionParams{
		PlayerID:        s.PlayerID,
		ServerID:        s.ServerID,
		ProxyID:         s.ProxyID,
		Hidden:          s.Hidden,
		SkinTexture:     s.SkinTexture,
		SkinSignature:   s.SkinSignature,
		ProtocolVersion: s.ProtocolVersion,
		PType:           s.PType,
		PState:          s.PState,
		PInstanceID:     s.PInstanceID,
		PMapID:          s.PMapID,
		PStartTime:      s.PStartTime,
	}); err != nil {
		return fmt.Errorf("failed to update session: %w", err)
	}

	var presence *kafkaModel.Presence
	if s.PType != nil {
		presence = &kafkaModel.Presence{
			Type:       kafkaModel.PresenceType(*s.PType),
			State:      *s.PState,
			InstanceId: *s.PInstanceID,
			MapId:      *s.PMapID,
			StartTime:  *s.PStartTime,
		}
	}

	go t.sendSessionUpdate(ctx, kafkaModel.SessionUpdateMessage{
		Action:   kafkaModel.Session_Update,
		PlayerId: s.PlayerID,
		Session: &kafkaModel.Session{
			PlayerId:        s.PlayerID,
			CreatedAt:       s.CreatedAt,
			ProxyId:         s.ProxyID,
			Hidden:          s.Hidden,
			Username:        s.Username,
			ProtocolVersion: int64(s.ProtocolVersion),
			Skin: kafkaModel.Skin{
				Texture:   s.SkinTexture,
				Signature: s.SkinSignature,
			},
			Presence: presence,
		},
		Metadata: metadata,
	})

	return nil
}

func (t *Tracker) sendSessionUpdate(ctx context.Context, msg kafkaModel.SessionUpdateMessage) {
	if err := t.jetStream.PublishJSONAsync(ctx, msg); err != nil {
		zap.S().Errorw("failed to publish session update message", "error", err)
	}
}
