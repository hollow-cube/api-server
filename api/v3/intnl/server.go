//go:generate go tool github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen -o server.gen.go -package intnl -generate types,strict-server,std-http-server openapi.yaml
///go:generate go tool github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen -o client.gen.go -package intnl -generate client openapi.yaml

package intnl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	v2Internal "github.com/hollow-cube/api-server/api/v2/intnl"
	"github.com/hollow-cube/api-server/config"
	"github.com/hollow-cube/api-server/internal/pkg/natsutil"
	"github.com/hollow-cube/api-server/internal/pkg/posthog"
	"github.com/hollow-cube/api-server/internal/playerdb"
	"github.com/hollow-cube/api-server/internal/world"
	"github.com/hollow-cube/api-server/pkg/kafkaModel"
	pplayer "github.com/hollow-cube/api-server/pkg/player"
	"github.com/nats-io/nats.go/jetstream"
	dto "github.com/prometheus/client_model/go"

	"github.com/google/go-github/v56/github"
	playerService "github.com/hollow-cube/api-server/api/v2/intnl"
	"github.com/hollow-cube/api-server/internal/db"
	"github.com/hollow-cube/api-server/internal/pkg/handler"
	"github.com/hollow-cube/api-server/internal/pkg/model"
	"github.com/hollow-cube/api-server/internal/pkg/player"
	"github.com/hollow-cube/api-server/internal/pkg/server"
	"github.com/hollow-cube/api-server/internal/pkg/tracefx"
	"github.com/prometheus/common/expfmt"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"k8s.io/client-go/kubernetes"
)

var _ StrictServerInterface = (*serverImpl)(nil)

const maintenanceMessage = `
<bold><red>The server is currently undergoing maintenance.</red></bold>

<white><strikethrough>                </strikethrough> [ ʟɪɴᴋꜱ ] <strikethrough>                </strikethrough></white>

<gray>ᴅɪꜱᴄᴏʀᴅ: <click:open_url:'https://discord.hollowcube.net'><underlined><blue>discord.hollowcube.net</blue></underlined></click></gray>
<gray>ᴡᴇʙꜱɪᴛᴇ: <click:open_url:'https://hollowcube.net'><underlined><blue>hollowcube.net</blue></underlined></click></gray>
`

const wrongVersionMessage = `
<bold><red>Your Minecraft version is not supported.</red></bold>

<gray>Please try again on a supported version: <white>1.21.7 - 26.4.1</white></gray>

<white><strikethrough>                </strikethrough> [ ʟɪɴᴋꜱ ] <strikethrough>                </strikethrough></white>

<gray>ᴅɪꜱᴄᴏʀᴅ: <click:open_url:'https://discord.hollowcube.net'><underlined><blue>discord.hollowcube.net</blue></underlined></click></gray>
<gray>ᴡᴇʙꜱɪᴛᴇ: <click:open_url:'https://hollowcube.net'><underlined><blue>hollowcube.net</blue></underlined></click></gray>
`

const vanishHost = "vanish.hollowcube.dev."

var allowedProtocolVersions = [...]int{
	772, // 1.21.7, 1.21.8
	773, // 1.21.9, 1.21.10
	774, // 1.21.11
	775, // 26.1, 26.1.1
	776, // 26.2
	777, // 26.3
	778, // 26.4
	779, // 26.4.1
}

// Let in only through the staging proxy and in local development, so a client version can be tried
// out before production accepts it. Proxies identify themselves by pod name.
const stagingProxyPrefix = "mapmaker-proxy-staging-"

var stagingProtocolVersions = [...]int{}

type serverImpl struct {
	invites   *handler.InviteManager
	jetStream *natsutil.JetStreamWrapper
	gh        *github.Client

	queries *db.Queries

	playerHandler *v2Internal.Server
	playerStore   *playerdb.Store
	playerTracker *player.Tracker
	serverTracker *server.Tracker
	worldTracker  *world.Tracker

	k8s    *kubernetes.Clientset
	config *config.Config
}

type ServerParams struct {
	fx.In

	Invites   *handler.InviteManager
	JetStream *natsutil.JetStreamWrapper
	GitHub    *github.Client

	Queries *db.Queries

	PlayerHandler v2Internal.StrictServerInterface
	PlayerStore   *playerdb.Store
	PlayerTracker *player.Tracker
	ServerTracker *server.Tracker
	WorldTracker  *world.Tracker

	K8s    *kubernetes.Clientset
	Config *config.Config
}

func NewServer(params ServerParams) (StrictServerInterface, error) {
	err := params.JetStream.UpsertStream(context.Background(), jetstream.StreamConfig{
		Name:       "MAP_JOINS",
		Subjects:   []string{"map-join.>"},
		Retention:  jetstream.LimitsPolicy,
		Storage:    jetstream.FileStorage,
		MaxAge:     10 * time.Minute,
		Duplicates: 60 * time.Second,
	})
	if err != nil {
		return nil, err
	}

	return &serverImpl{
		invites:       params.Invites,
		jetStream:     params.JetStream,
		gh:            params.GitHub,
		queries:       params.Queries,
		playerHandler: params.PlayerHandler.(*v2Internal.Server),
		playerStore:   params.PlayerStore,
		playerTracker: params.PlayerTracker,
		serverTracker: params.ServerTracker,
		worldTracker:  params.WorldTracker,
		k8s:           params.K8s,
		config:        params.Config,
	}, nil
}

func (s *serverImpl) CreateSession(ctx context.Context, request CreateSessionRequestObject) (CreateSessionResponseObject, error) {
	punishment, err := s.playerStore.GetActivePunishment(ctx, string(playerService.PunishmentTypeBan), request.PlayerId)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("failed to get active punishment: %w", err)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return &CreateSession403JSONResponse{SessionDeniedResponseJSONResponse{
			Type:    "ban",
			Message: model.FormatPunishmentMessage(&punishment),
		}}, nil
	}

	if request.Body.ProtocolVersion != nil && !s.protocolVersionAllowed(request.Body.Proxy, *request.Body.ProtocolVersion) {
		return &CreateSession403JSONResponse{SessionDeniedResponseJSONResponse{
			Type:    "wrong_version",
			Message: wrongVersionMessage,
		}}, nil
	}

	// TODO check if already online

	// Get/create/update the player data object
	pd, err := s.getOrCreatePlayerData(ctx, request.PlayerId, request.Body.Username, request.Body.Ip, request.Body.Skin)
	if err != nil {
		return nil, err
	}
	s.updatePlayerDataFromJoin(pd, request.Body.Username, request.Body.Ip, request.Body.Skin, request.Body.ConnectedHost)

	isMaintenance := s.config.Env != "tilt" && posthog.IsFeatureEnabledRemote(ctx, "maintenance", pd.Id)
	if isMaintenance && !pplayer.Has(pd.Permissions, pplayer.FlagGenericStaff) {
		return &CreateSession403JSONResponse{SessionDeniedResponseJSONResponse{
			Type:    "maintenance",
			Message: maintenanceMessage,
		}}, nil
	}

	protocolVersion := 0
	if request.Body.ProtocolVersion != nil {
		protocolVersion = *request.Body.ProtocolVersion
	}
	version := "unknown"
	if request.Body.Version != nil {
		version = *request.Body.Version
	}

	zap.S().Infow("creating session", "request", request, "version", version, "pvn", protocolVersion)

	skinTexture, skinSignature := "", ""
	if request.Body.Skin != nil {
		skinTexture = request.Body.Skin.Texture
		skinSignature = request.Body.Skin.Signature
	}
	_, err = s.playerTracker.CreateSession(ctx, request.Body.Proxy, nil, pd, skinTexture, skinSignature,
		request.Body.ConnectedHost, request.Body.Ip, protocolVersion, version)
	if err != nil {
		return nil, fmt.Errorf("failed to create session: %w", err)
	}

	pdRaw, err := json.Marshal(pd)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal player data: %w", err)
	}
	return rawPlayerDataResponse(pdRaw), nil
}

func (s *serverImpl) DeleteSession(ctx context.Context, request DeleteSessionRequestObject) (DeleteSessionResponseObject, error) {
	duration, err := s.playerTracker.DeleteSession(ctx, request.PlayerId, request.Params.Proxy)
	if err != nil {
		return nil, fmt.Errorf("failed to delete session: %w", err)
	}
	if duration <= 0 {
		// Nothing to delete, or the session has moved to another proxy since the caller last saw it.
		return DeleteSession404Response{}, nil
	}

	r, err := s.playerHandler.UpdatePlayerData(ctx, v2Internal.UpdatePlayerDataRequestObject{
		PlayerId: request.PlayerId,
		Body:     &v2Internal.PlayerDataUpdateRequest{PlaytimeInc: &duration},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to update player data: %w", err)
	}
	if _, ok := r.(playerService.UpdatePlayerData200Response); !ok {
		return nil, fmt.Errorf("unexpected response from player service: %v", r)
	}

	// Additionally set player to offline. Can be merged with [playerHandler.UpdatePlayerData] in the future
	// when this is migrated to v4Internal API
	if err = s.playerStore.UpdatePlayerData(ctx, playerdb.UpdatePlayerDataParams{
		ID:     request.PlayerId,
		Online: new(false),
	}); err != nil {
		return nil, fmt.Errorf("failed to update player online state: %w", err)
	}

	return DeleteSession200Response{}, nil
}

func (s *serverImpl) TransferSession(ctx context.Context, request TransferSessionRequestObject) (TransferSessionResponseObject, error) {
	pdResp, err := s.playerHandler.GetPlayerData(ctx, v2Internal.GetPlayerDataRequestObject{PlayerId: request.PlayerId})
	if err != nil {
		return nil, fmt.Errorf("failed to get player data: %w", err)
	}
	pd, ok := pdResp.(v2Internal.GetPlayerData200JSONResponse)
	if !ok {
		return nil, fmt.Errorf("unexpected response from player service: %v", pdResp)
	}

	session, isFirstTransfer, err := s.playerTracker.TransferSession(ctx, request.PlayerId, &kafkaModel.Presence{
		Type:       kafkaModel.PresenceType(request.Body.Type),
		State:      request.Body.State,
		InstanceId: request.Body.Server,
		MapId:      request.Body.Map,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to transfer session: %w", err)
	} else if session == nil {
		return TransferSession404Response{}, nil
	}

	// TODO: obviously gross, should fix
	s1, err := json.Marshal(pd)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal player data: %w", err)
	}
	pdIf := make(map[string]interface{})
	if err = json.Unmarshal(s1, &pdIf); err != nil {
		return nil, fmt.Errorf("failed to unmarshal player data: %w", err)
	}

	return TransferSession201JSONResponse{TransferSessionResponseJSONResponse{
		Data:    pdIf,
		IsJoin:  isFirstTransfer,
		Session: sessionToApi(session),
	}}, nil
}

func (s *serverImpl) UpdateSessionProperties(ctx context.Context, request UpdateSessionPropertiesRequestObject) (UpdateSessionPropertiesResponseObject, error) {
	// TODO: Not sure if this needs locking or anything but for now its just vanish which definitely shouldn't
	session, err := s.playerTracker.GetSession(ctx, request.PlayerId)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch session: %w", err)
	} else if session == nil {
		return SessionNotFoundResponse{}, nil
	}

	var changed bool
	if request.Body.Hidden != nil && session.Hidden != *request.Body.Hidden {
		session.Hidden = *request.Body.Hidden
		changed = true
	}

	if changed {
		metadata := make(map[string]interface{})
		if request.Body.Metadata != nil {
			metadata = *request.Body.Metadata
		}
		err = s.playerTracker.UpdateSessionWithMetadata(ctx, session, metadata)
		if err != nil {
			return nil, err
		}

		// Update the player online status since Player.Online = sessionExists && notVanished
		if err = s.playerStore.UpdatePlayerData(ctx, playerdb.UpdatePlayerDataParams{
			ID:     request.PlayerId,
			Online: new(!session.Hidden),
		}); err != nil {
			return nil, fmt.Errorf("failed to update player online state: %w", err)
		}
	}

	return UpdateSessionProperties200JSONResponse{
		SessionDataJSONResponse(sessionToApi(session)),
	}, nil
}

func (s *serverImpl) SyncServer(ctx context.Context, request SyncServerRequestObject) (SyncServerResponseObject, error) {
	allSessions, err := s.playerTracker.GetAllSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch all sessions: %w", err)
	}

	result := make(SessionList, len(allSessions))
	for i, session := range allSessions {
		result[i] = sessionToApi(session)
	}
	return SyncServer200JSONResponse(result), nil
}

func (s *serverImpl) JoinHub(ctx context.Context, request JoinHubRequestObject) (JoinHubResponseObject, error) {
	var excluding string
	if request.Body != nil && request.Body.Exclude != nil {
		excluding = *request.Body.Exclude
	}
	hubServers, err := s.serverTracker.GetActiveServersWithRole(ctx, "hub", excluding)
	if err != nil {
		return nil, fmt.Errorf("failed to get active hub servers: %w", err)
	} else if len(hubServers) == 0 {
		return JoinHub503Response{}, nil
	}

	state, err := s.serverTracker.GetState(ctx, hubServers[0])
	if err != nil {
		return nil, fmt.Errorf("failed to get hub server state: %w", err)
	}

	return JoinHub200JSONResponse{MapJoinSuccessJSONResponse{
		Server:          state.ID,
		ServerClusterIP: state.ClusterIp,
		ProtocolVersion: int(state.ProtocolVersion),
	}}, nil
}

func (s *serverImpl) JoinMap(ctx context.Context, request JoinMapRequestObject) (JoinMapResponseObject, error) {
	state, err := s.findServerForMap(ctx, request)
	if errors.Is(err, world.ErrNoServerAvailable) {
		return JoinMap503Response{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to find server for map: %w", err)
	}

	posthog.Enqueue(posthog.Capture{
		Event:      "map_joined",
		DistinctId: request.Body.Player,
		Properties: posthog.NewProperties().
			Set("player_id", request.Body.Player).
			Set("map_id", request.Body.Map).
			Set("state", request.Body.State).
			Set("source", request.Body.Source).
			Set("$geoip_disable", true),
	})
	err = s.sendMapJoinMessage(ctx, model.MapJoinInfoMessage{
		ServerId: state.ID,
		PlayerId: request.Body.Player,
		MapId:    request.Body.Map,
		State:    request.Body.State,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to send map join message: %w", err)
	}

	return JoinMap200JSONResponse{MapJoinSuccessJSONResponse{
		Server:          state.ID,
		ServerClusterIP: state.ClusterIp,
		ProtocolVersion: int(state.ProtocolVersion),
	}}, nil
}

func (s *serverImpl) findServerForMap(ctx context.Context, request JoinMapRequestObject) (*db.ServerState, error) {
	if request.Body.State == "playing" && !s.config.MapIsolate.Disabled {
		var isolateOverride string
		if request.Body.Isolate != nil && request.Body.Isolate.Override != nil {
			isolateOverride = *request.Body.Isolate.Override
		}
		zap.S().Infow("using map isolate for request", "player", request.Body.Player, "map", request.Body.Map)
		return s.serverTracker.AllocServerForMap(ctx, request.Body.Map, isolateOverride)
	}

	// Same states the map server opens an editor world for (Presence.MAP_BUILDING_STATES in mapmaker).
	editing := request.Body.State == "editing" || request.Body.State == "testing"
	return s.worldTracker.FindServerForMap(ctx, request.Body.Map, editing)
}

func (s *serverImpl) GetServerStats(ctx context.Context, request GetServerStatsRequestObject) (GetServerStatsResponseObject, error) {
	srv, err := s.serverTracker.GetState(ctx, request.ServerId)
	if err != nil {
		return nil, fmt.Errorf("failed to get server state: %w", err)
	} else if srv == nil {
		return GetServerStats404Response{}, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+srv.ClusterIp+":9124/metrics", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	res, err := tracefx.DefaultHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get metrics: %w", err)
	}
	defer res.Body.Close()

	parser := expfmt.TextParser{}
	metrics, err := parser.TextToMetricFamilies(res.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to parse metrics: %w", err)
	}

	containerUsed := int(getMetricValue(metrics, "process_resident_memory_bytes", nil))
	vmUsed := int(getMetricValue(metrics, "jvm_memory_bytes_used", map[string]string{"area": "heap"}))
	vmCommitted := int(getMetricValue(metrics, "jvm_memory_bytes_committed", map[string]string{"area": "heap"}))
	vmMax := int(getMetricValue(metrics, "jvm_memory_bytes_max", map[string]string{"area": "heap"}))
	vmPercent := float32(float64(vmUsed) / float64(vmCommitted) * 100)
	offHeap := containerUsed - vmCommitted

	return &GetServerStats200JSONResponse{
		ContainerUsed: &containerUsed,
		OffHeap:       &offHeap,
		VmCommitted:   &vmCommitted,
		VmMax:         &vmMax,
		VmPercent:     &vmPercent,
		VmUsed:        &vmUsed,
	}, nil
}

func getMetricValue(families map[string]*dto.MetricFamily, name string, labels map[string]string) float64 {
	family, ok := families[name]
	if !ok {
		return 0
	}

	for _, metric := range family.Metric {
		if matchLabels(metric.Label, labels) {
			if metric.Gauge != nil {
				return metric.Gauge.GetValue()
			}
			if metric.Counter != nil {
				return metric.Counter.GetValue()
			}
			if metric.Untyped != nil {
				return metric.Untyped.GetValue()
			}
		}
	}
	return 0
}

func matchLabels(metricLabels []*dto.LabelPair, want map[string]string) bool {
	if want == nil {
		return true
	}
	labelMap := make(map[string]string)
	for _, lp := range metricLabels {
		labelMap[lp.GetName()] = lp.GetValue()
	}
	for k, v := range want {
		if labelMap[k] != v {
			return false
		}
	}
	return true
}

func (s *serverImpl) findExistingMapState(ctx context.Context, mapId string) bool {
	_, err := s.queries.GetFirstServerStateByMap(ctx, mapId)
	return err == nil
}

func (s *serverImpl) getOrCreatePlayerData(ctx context.Context, playerId, username, ip string, skin *PlayerSkin) (*v2Internal.PlayerData, error) {
	pdResp, err := s.playerHandler.GetPlayerData(ctx, v2Internal.GetPlayerDataRequestObject{PlayerId: playerId})
	if err != nil {
		return nil, fmt.Errorf("failed to get player data: %w", err)
	}
	switch pdResp := pdResp.(type) {
	case v2Internal.GetPlayerData200JSONResponse:
		return new(playerService.PlayerData(pdResp)), nil
	case v2Internal.GetPlayerData404Response:
		var playerSkin *playerService.PlayerSkin
		if skin != nil {
			playerSkin = &playerService.PlayerSkin{
				Texture:   skin.Texture,
				Signature: skin.Signature,
			}
		}

		createResp, err := s.playerHandler.CreatePlayerData(ctx, v2Internal.CreatePlayerDataRequestObject{
			Body: &v2Internal.CreatePlayerDataJSONRequestBody{
				Id:       playerId,
				Ip:       ip,
				Username: username,
				Skin:     playerSkin,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create player data: %w", err)
		}
		if pd, ok := createResp.(playerService.CreatePlayerData201JSONResponse); ok {
			return new(playerService.PlayerData(pd)), nil
		}

		return nil, fmt.Errorf("unexpected create response from player service: %T", createResp)
	default:
		return nil, fmt.Errorf("unexpected get response from player service: %T", pdResp)
	}
}

func (s *serverImpl) updatePlayerDataFromJoin(pd *v2Internal.PlayerData, newUsername, newIp string, newSkin *PlayerSkin, connectedHost *string) {
	syncUpdate := false
	now := time.Now()
	pd.LastOnline = now
	pdUpdate := playerService.PlayerDataUpdateRequest{LastOnline: &now}

	newIps := []string{newIp}
	pdUpdate.IpHistory = &newIps

	if pd.Username != newUsername {
		pd.Username = newUsername
		pdUpdate.Username = &newUsername
		syncUpdate = true
	}
	if newSkin != nil && (pd.Skin == nil || pd.Skin.Texture != newSkin.Texture || pd.Skin.Signature != newSkin.Signature) {
		pd.Skin = &playerService.PlayerSkin{
			Texture:   newSkin.Texture,
			Signature: newSkin.Signature,
		}
		pdUpdate.Skin = pd.Skin
	}
	isHidden := connectedHost != nil && *connectedHost == vanishHost && pplayer.Has(pd.Permissions, pplayer.FlagGenericStaff)
	if isHidden {
		pdUpdate.SettingsUpdates = new(v2Internal.PlayerSettings{
			kafkaModel.SettingKey_Hidden: true,
		})
		pd.Settings[kafkaModel.SettingKey_Hidden] = true
	}

	// If the username changed we need to block here while updating it, otherwise no need
	updateFunc := func() {
		// Do not use request context because it gets cancelled
		ctx, cancel := context.WithTimeout(context.Background(), time.Second*15)
		defer cancel()
		r, err := s.playerHandler.UpdatePlayerData(ctx, v2Internal.UpdatePlayerDataRequestObject{
			PlayerId: pd.Id,
			Body:     &pdUpdate,
		})
		if err != nil {
			zap.S().Errorw("failed to update player data", "update", pdUpdate, "error", err)
		}
		if _, ok := r.(playerService.UpdatePlayerData200Response); !ok {
			zap.S().Errorw("unexpected response from player service when updating player data", "update", pdUpdate, "response", r)
		}

		// Set Online based on whether they are vanished or not.
		// This can be merged with the playerHandler.UpdatePlayerData in the future when it's migrated to v4Internal
		if err = s.playerStore.UpdatePlayerData(ctx, playerdb.UpdatePlayerDataParams{
			ID:     pd.Id,
			Online: new(!isHidden),
		}); err != nil {
			zap.S().Errorw("failed to update player online state", "playerId", pd.Id, "error", err)
		}
	}
	if syncUpdate {
		updateFunc()
	} else {
		go updateFunc()
	}
}

func (s *serverImpl) sendMapJoinMessage(ctx context.Context, msg model.MapJoinInfoMessage) error {
	if err := s.jetStream.PublishJSONAsync(ctx, msg); err != nil {
		return fmt.Errorf("failed to publish invite message: %w", err)
	}
	return nil
}

type rawPlayerDataResponse []byte

func (response rawPlayerDataResponse) VisitCreateSessionResponse(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(201)

	_, err := w.Write(response)
	return err
}

func sessionToApi(session *db.GetPlayerSessionRow) PlayerSession {
	serverId := ""
	if session.ServerID != nil {
		serverId = *session.ServerID
	}
	var presence Presence
	if session.PType != nil {
		presence = Presence{
			Type:       string(*session.PType),
			State:      *session.PState,
			InstanceId: *session.PInstanceID,
			MapId:      *session.PMapID,
		}
	}
	return PlayerSession{
		PlayerId:  session.PlayerID,
		CreatedAt: session.CreatedAt.Format(time.RFC3339),
		ProxyId:   session.ProxyID,
		ServerId:  serverId,
		Hidden:    session.Hidden,
		Username:  session.Username,
		Skin: &PlayerSkin{
			Texture:   session.SkinTexture,
			Signature: session.SkinSignature,
		},
		Presence: presence,
	}
}

func (s *serverImpl) protocolVersionAllowed(proxy string, protocolVersion int) bool {
	if slices.Contains(allowedProtocolVersions[:], protocolVersion) {
		return true
	}
	staging := s.config.Env == "tilt" || strings.HasPrefix(proxy, stagingProxyPrefix)
	return staging && slices.Contains(stagingProtocolVersions[:], protocolVersion)
}
