package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mr-karan/filemonk/internal/database/sqlc"
	"github.com/mr-karan/filemonk/internal/model"
)

// AppAccessTokenPrefix marks the tokens of connected apps. They work at the MCP
// endpoint only.
const AppAccessTokenPrefix = "fm_oat_"

const (
	appCodeLife = 2 * time.Minute
	// AppAccessLife is how long an app can work before it renews its access.
	AppAccessLife = time.Hour
	// appRefreshLife ends the connection of an app that nobody uses.
	appRefreshLife = 30 * 24 * time.Hour

	connectedAppLimit = 200
)

const (
	appCode    = "code"
	appAccess  = "access"
	appRefresh = "refresh"
)

var (
	// ErrInvalidGrant means that a code or refresh token gives no access.
	ErrInvalidGrant         = errors.New("the code or refresh token is not valid")
	ErrConnectedAppNotFound = errors.New("connected app not found")
	// ErrRenewedTooOften leaves the refresh token usable.
	ErrRenewedTooOften = errors.New("the app renews its access too often")
)

type ConnectedAppRepository struct {
	db *DB
}

func NewConnectedAppRepository(db *DB) *ConnectedAppRepository {
	return &ConnectedAppRepository{db: db}
}

// AppTokens is the only copy of the tokens. The database keeps their hashes.
type AppTokens struct {
	App             *model.ConnectedApp
	Access, Refresh string
}

// Connect records what a person allowed and returns a code that the app
// exchanges for its first tokens. passwordVersion belongs to the session that
// approved the app: a password reset that finishes in between must win.
func (r *ConnectedAppRepository) Connect(ctx context.Context, app model.ConnectedApp, passwordVersion int64, redirectURI, challenge string, audit AuditEvent[*model.ConnectedApp]) (string, error) {
	code, hash, err := generateToken("fm_oac_")
	if err != nil {
		return "", err
	}
	_, err = changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.ConnectedApp, error) {
		version, err := queries.LockActiveUser(ctx, app.UserID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("lock account for connected app: %w", err)
		}
		if version != passwordVersion {
			return nil, ErrPasswordChanged
		}
		row, err := queries.CreateOAuthConnection(ctx, sqlc.CreateOAuthConnectionParams{
			ID: NewUUID(), UserID: app.UserID, ClientID: app.ClientID, ClientName: app.Name,
			ProjectID: UUIDToNullable(app.ProjectID), ReadOnly: app.ReadOnly,
		})
		if err != nil {
			return nil, fmt.Errorf("create app connection: %w", err)
		}
		err = queries.CreateOAuthToken(ctx, sqlc.CreateOAuthTokenParams{
			ID: NewUUID(), ConnectionID: row.ID, Kind: appCode, TokenHash: hash,
			RedirectUri: &redirectURI, CodeChallenge: &challenge, Lifetime: interval(appCodeLife),
		})
		if err != nil {
			return nil, fmt.Errorf("create app code: %w", err)
		}
		return connectedAppModel(row), nil
	})
	if err != nil {
		return "", err
	}
	return code, nil
}

// Exchange spends a code. The app proves that the code is its own: verify gets
// the return address and challenge that the code was made for.
func (r *ConnectedAppRepository) Exchange(ctx context.Context, clientID, code string, verify func(redirectURI, challenge string) bool, onReuse AuditEvent[*model.ConnectedApp]) (*AppTokens, error) {
	return r.spend(ctx, appCode, clientID, code, func(token sqlc.OauthToken) error {
		if token.RedirectUri == nil || token.CodeChallenge == nil || !verify(*token.RedirectUri, *token.CodeChallenge) {
			return ErrInvalidGrant
		}
		return nil
	}, onReuse)
}

// Renew spends a refresh token. allow bounds how often a connection does that,
// because every spent token is kept until it expires.
func (r *ConnectedAppRepository) Renew(ctx context.Context, clientID, refresh string, allow func(connection uuid.UUID) bool, onReuse AuditEvent[*model.ConnectedApp]) (*AppTokens, error) {
	return r.spend(ctx, appRefresh, clientID, refresh, func(token sqlc.OauthToken) error {
		if !allow(token.ConnectionID) {
			return ErrRenewedTooOften
		}
		return nil
	}, onReuse)
}

// spend trades a code or refresh token for new tokens. Each works once. A
// second use means that two parties hold it, and FileMonk cannot tell which one
// is the app, so the connection ends.
func (r *ConnectedAppRepository) spend(ctx context.Context, kind, clientID, raw string, check func(sqlc.OauthToken) error, onReuse AuditEvent[*model.ConnectedApp]) (*AppTokens, error) {
	tx, queries, err := r.db.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	hash := HashToken(raw)
	userID, err := queries.GetOAuthTokenUser(ctx, sqlc.GetOAuthTokenUserParams{TokenHash: hash, Kind: kind})
	if err != nil {
		return nil, grantError("find app token", err)
	}
	// Changes to an account lock it first, so this does too.
	if _, err := queries.LockActiveUser(ctx, userID); err != nil {
		return nil, grantError("lock account of app token", err)
	}
	row, err := queries.LockOAuthToken(ctx, sqlc.LockOAuthTokenParams{TokenHash: hash, Kind: kind})
	if err != nil {
		return nil, grantError("lock app token", err)
	}
	token, connection := row.OauthToken, row.OauthConnection
	if connection.ClientID != clientID || connection.RevokedAt.Valid {
		return nil, ErrInvalidGrant
	}
	if token.UsedAt.Valid {
		ended, err := queries.EndOAuthConnection(ctx, connection.ID)
		if err != nil {
			return nil, fmt.Errorf("end app connection: %w", err)
		}
		if err := onReuse.record(ctx, queries, connectedAppModel(ended)); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit end of app connection: %w", err)
		}
		return nil, ErrInvalidGrant
	}
	if row.Expired {
		return nil, ErrInvalidGrant
	}
	if err := check(token); err != nil {
		return nil, err
	}
	if err := queries.SpendOAuthToken(ctx, token.ID); err != nil {
		return nil, fmt.Errorf("spend app token: %w", err)
	}

	out := &AppTokens{App: connectedAppModel(connection)}
	for _, next := range []struct {
		kind, prefix string
		life         time.Duration
		raw          *string
	}{
		{appAccess, AppAccessTokenPrefix, AppAccessLife, &out.Access},
		{appRefresh, "fm_ort_", appRefreshLife, &out.Refresh},
	} {
		raw, hash, err := generateToken(next.prefix)
		if err != nil {
			return nil, err
		}
		err = queries.CreateOAuthToken(ctx, sqlc.CreateOAuthTokenParams{
			ID: NewUUID(), ConnectionID: connection.ID, Kind: next.kind, TokenHash: hash, Lifetime: interval(next.life),
		})
		if err != nil {
			return nil, fmt.Errorf("create app %s token: %w", next.kind, err)
		}
		*next.raw = raw
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit app tokens: %w", err)
	}
	return out, nil
}

func grantError(action string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidGrant
	}
	return fmt.Errorf("%s: %w", action, err)
}

// GetByAccessToken returns nil if the token gives no access.
func (r *ConnectedAppRepository) GetByAccessToken(ctx context.Context, token string) (*model.ConnectedApp, error) {
	return liveApp(r.db.Queries.GetOAuthConnectionByAccessToken(ctx, HashToken(token)))
}

// GetByID returns nil if the app was disconnected.
func (r *ConnectedAppRepository) GetByID(ctx context.Context, id uuid.UUID) (*model.ConnectedApp, error) {
	return liveApp(r.db.Queries.GetLiveOAuthConnection(ctx, id))
}

func liveApp(row sqlc.OauthConnection, err error) (*model.ConnectedApp, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get connected app: %w", err)
	}
	return connectedAppModel(row), nil
}

// ListByUser returns the apps that still have access, newest first.
func (r *ConnectedAppRepository) ListByUser(ctx context.Context, userID uuid.UUID) ([]*model.ConnectedApp, error) {
	rows, err := r.db.Queries.ListOAuthConnections(ctx, sqlc.ListOAuthConnectionsParams{UserID: userID, Limit: connectedAppLimit})
	if err != nil {
		return nil, fmt.Errorf("list connected apps: %w", err)
	}
	apps := make([]*model.ConnectedApp, 0, len(rows))
	for _, row := range rows {
		app := connectedAppModel(row.OauthConnection)
		app.ProjectSlug = row.ProjectSlug
		apps = append(apps, app)
	}
	return apps, nil
}

// Disconnect ends an app's access at once.
func (r *ConnectedAppRepository) Disconnect(ctx context.Context, id, userID uuid.UUID, audit AuditEvent[*model.ConnectedApp]) error {
	_, err := changeWithEvent(ctx, r.db, audit, func(queries *sqlc.Queries) (*model.ConnectedApp, error) {
		row, err := queries.DisconnectOAuthConnection(ctx, sqlc.DisconnectOAuthConnectionParams{ID: id, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrConnectedAppNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("disconnect app: %w", err)
		}
		return connectedAppModel(row), nil
	})
	return err
}

func (r *ConnectedAppRepository) TouchLastUsed(ctx context.Context, id uuid.UUID) error {
	if err := r.db.Queries.UpdateOAuthConnectionLastUsed(ctx, id); err != nil {
		return fmt.Errorf("record app usage: %w", err)
	}
	return nil
}

func (r *ConnectedAppRepository) CleanupExpired(ctx context.Context) error {
	if err := r.db.Queries.DeleteExpiredOAuthTokens(ctx); err != nil {
		return fmt.Errorf("delete expired app tokens: %w", err)
	}
	if err := r.db.Queries.DeleteEndedOAuthConnections(ctx); err != nil {
		return fmt.Errorf("delete ended app connections: %w", err)
	}
	return nil
}

func connectedAppModel(row sqlc.OauthConnection) *model.ConnectedApp {
	return &model.ConnectedApp{
		ID: row.ID, UserID: row.UserID, ClientID: row.ClientID, Name: row.ClientName,
		ProjectID: NullableToUUIDPtr(row.ProjectID), ReadOnly: row.ReadOnly,
		CreatedAt: row.CreatedAt, LastUsedAt: TimestamptzToTimePtr(row.LastUsedAt),
	}
}
