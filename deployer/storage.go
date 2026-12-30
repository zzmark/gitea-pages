package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// TokenStore stores user tokens with SQLite persistence
type TokenStore struct {
	mu                  sync.RWMutex
	tokens              map[string]*UserToken
	registrationResults map[string]*WebhookRegistrationResult // In-memory only, updated async
	db                  *sql.DB
	dbPath              string
	cleanupStop         chan struct{}
	cleanupDone         chan struct{}
	closeOnce           sync.Once
	closeErr            error
}

// NewTokenStore creates a plaintext SQLite store.
func NewTokenStore(dataDir string) (*TokenStore, error) {
	// Ensure data directory exists
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("create token data directory: %w", err)
	}

	dbPath := filepath.Join(dataDir, "tokens.db")

	store := &TokenStore{
		tokens:              make(map[string]*UserToken),
		registrationResults: make(map[string]*WebhookRegistrationResult),
		dbPath:              dbPath,
	}

	if err := store.initDB(); err != nil {
		return nil, err
	}

	if err := store.loadFromDB(); err != nil {
		_ = store.Close()
		return nil, err
	}
	store.startDeliveryCleanup()

	log.Printf("Token store initialized with SQLite persistence: %s", dbPath)
	return store, nil
}

// initDB initializes the SQLite database
func (s *TokenStore) initDB() (err error) {
	// Configure the pure-Go SQLite driver to wait briefly for locks and use WAL.
	dsn := fmt.Sprintf("%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", s.dbPath)

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()

	// Set connection pool settings for SQLite
	db.SetMaxOpenConns(1) // SQLite works best with single connection
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0) // Don't close connections

	// Test connection with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("failed to ping database: %w", err)
	}

	// Restrict database file permissions
	if err := os.Chmod(s.dbPath, 0600); err != nil {
		log.Printf("Warning: Failed to set database permissions: %v", err)
	}

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin token schema transaction: %w", err)
	}
	defer tx.Rollback()

	var hasLegacyTable int
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'user_tokens_v2')`).Scan(&hasLegacyTable)
	if err != nil {
		return fmt.Errorf("inspect legacy token schema: %w", err)
	}
	if hasLegacyTable == 1 {
		return fmt.Errorf("old encrypted database is unsupported; remove tokens.db and authorize users again")
	}
	var existingTokens int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='user_tokens')`).Scan(&existingTokens); err != nil {
		return err
	}
	if existingTokens == 1 {
		var hasMarker int
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='schema_info')`).Scan(&hasMarker); err != nil {
			return err
		}
		if hasMarker == 0 {
			return fmt.Errorf("old database schema is unsupported; remove tokens.db and authorize users again")
		}
		var version int
		if err := tx.QueryRow(`SELECT version FROM schema_info LIMIT 1`).Scan(&version); err != nil || version != 3 {
			return fmt.Errorf("unsupported database version; remove tokens.db and authorize users again")
		}
		rows, err := tx.Query(`PRAGMA table_info(user_tokens)`)
		if err != nil {
			return err
		}
		columns := map[string]bool{}
		for rows.Next() {
			var cid, notNull, primaryKey int
			var name, dataType string
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
				rows.Close()
				return err
			}
			columns[name] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, name := range []string{"username", "access_token", "refresh_token", "token_type", "expires_at", "created_at"} {
			if !columns[name] {
				return fmt.Errorf("old database schema is unsupported; remove tokens.db and authorize users again")
			}
		}
	}
	if err := createStorageSchema(context.Background(), tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit token schema transaction: %w", err)
	}

	s.db = db
	if err := s.cleanupExpiredDeliveries(context.Background()); err != nil {
		return fmt.Errorf("failed to clean expired webhook deliveries: %w", err)
	}
	return nil
}

// createStorageSchema creates the token and hook credential
// tables inside a caller-owned transaction.
func createStorageSchema(ctx context.Context, tx *sql.Tx) error {
	const createTableSQL = `
	CREATE TABLE IF NOT EXISTS schema_info (version INTEGER NOT NULL CHECK(version=3));
	INSERT INTO schema_info(version) SELECT 3 WHERE NOT EXISTS (SELECT 1 FROM schema_info);
	CREATE TABLE IF NOT EXISTS user_tokens (
		username TEXT PRIMARY KEY,
		access_token TEXT NOT NULL,
		refresh_token TEXT,
		token_type TEXT,
		expires_at DATETIME,
		created_at DATETIME NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_user_tokens_username ON user_tokens(username);
	CREATE TABLE IF NOT EXISTS hook_credentials (
		hook_key TEXT PRIMARY KEY,
		secret BLOB NOT NULL,
		principal_username TEXT NOT NULL,
		scope_type TEXT NOT NULL CHECK(scope_type IN ('user','organization')),
		scope_name TEXT NOT NULL,
		gitea_hook_id INTEGER NOT NULL,
		created_at DATETIME NOT NULL
	);
	CREATE TABLE IF NOT EXISTS webhook_deliveries (
		hook_key TEXT NOT NULL,
		delivery_id TEXT NOT NULL,
		received_at DATETIME NOT NULL,
		PRIMARY KEY (hook_key, delivery_id)
	);
	CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_received_at ON webhook_deliveries(received_at);
	CREATE TABLE IF NOT EXISTS organization_hook_authorizers (
		organization_name TEXT NOT NULL,
		username TEXT NOT NULL,
		hook_key TEXT NOT NULL,
		authorized_at DATETIME NOT NULL,
		PRIMARY KEY (organization_name, username),
		FOREIGN KEY (hook_key) REFERENCES hook_credentials(hook_key)
	);
	CREATE INDEX IF NOT EXISTS idx_organization_hook_authorizers_hook_key ON organization_hook_authorizers(hook_key);
	`

	_, err := tx.ExecContext(ctx, createTableSQL)
	if err != nil {
		return fmt.Errorf("create storage schema: %w", err)
	}
	return nil
}

const (
	deliveryRetentionPeriod = 7 * 24 * time.Hour
	deliveryCleanupInterval = 24 * time.Hour
)

func (s *TokenStore) startDeliveryCleanup() {
	if s.db == nil {
		return
	}
	s.cleanupStop = make(chan struct{})
	s.cleanupDone = make(chan struct{})
	go func() {
		defer close(s.cleanupDone)
		ticker := time.NewTicker(deliveryCleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := s.cleanupExpiredDeliveries(ctx); err != nil {
					log.Printf("Warning: Failed to clean expired webhook deliveries: %v", err)
				}
				cancel()
			case <-s.cleanupStop:
				return
			}
		}
	}()
}

func (s *TokenStore) cleanupExpiredDeliveries(ctx context.Context) error {
	if s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM webhook_deliveries WHERE received_at < ?`, time.Now().Add(-deliveryRetentionPeriod).UTC())
	return err
}

// loadFromDB loads all tokens from database into memory
func (s *TokenStore) loadFromDB() error {
	if s.db == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rows, err := s.db.QueryContext(ctx, `
		SELECT username, access_token, refresh_token, token_type, expires_at, created_at
		FROM user_tokens
	`)
	if err != nil {
		return fmt.Errorf("failed to query tokens: %w", err)
	}
	defer rows.Close()

	var storedTokens []UserToken
	for rows.Next() {
		var token UserToken
		var expiresAt, createdAt sql.NullTime
		var refreshToken sql.NullString

		err := rows.Scan(
			&token.Username,
			&token.AccessToken,
			&refreshToken,
			&token.TokenType,
			&expiresAt,
			&createdAt,
		)
		if err != nil {
			return fmt.Errorf("scan token row: %w", err)
		}

		token.RefreshToken = refreshToken.String
		if expiresAt.Valid {
			token.ExpiresAt = expiresAt.Time
		}
		if createdAt.Valid {
			token.CreatedAt = createdAt.Time
		}

		storedTokens = append(storedTokens, token)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, stored := range storedTokens {
		tokenCopy := stored
		s.tokens[tokenCopy.Username] = &tokenCopy
	}

	log.Printf("Loaded %d tokens from database", len(storedTokens))
	return nil
}

// Set stores a user token (in memory and database)
// Username is normalized to lowercase for consistent lookup
func (s *TokenStore) Set(username string, token *UserToken) error {
	if token == nil {
		return fmt.Errorf("token is required")
	}
	// Normalize username to lowercase
	normalizedUsername := strings.ToLower(username)
	tokenCopy := *token
	tokenCopy.Username = normalizedUsername

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.writeToken(&tokenCopy); err != nil {
		return fmt.Errorf("save token for user %s: %w", normalizedUsername, err)
	}
	s.tokens[normalizedUsername] = &tokenCopy
	log.Printf("Token saved to database for user: %s", normalizedUsername)
	return nil
}

// UpdateToken atomically replaces one token after applying update to a value copy.
func (s *TokenStore) UpdateToken(username string, update func(UserToken) UserToken) error {
	normalizedUsername := strings.ToLower(username)
	s.mu.Lock()
	defer s.mu.Unlock()

	current := s.tokens[normalizedUsername]
	if current == nil {
		return fmt.Errorf("token not found for user %s", normalizedUsername)
	}
	updated := update(*current)
	updated.Username = normalizedUsername
	if err := s.writeToken(&updated); err != nil {
		return err
	}
	s.tokens[normalizedUsername] = &updated
	return nil
}

func (s *TokenStore) writeToken(token *UserToken) error {
	if s.db == nil {
		return fmt.Errorf("token storage is unavailable")
	}
	if token.CreatedAt.IsZero() {
		token.CreatedAt = time.Now().UTC()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO user_tokens
			(username, access_token, refresh_token, token_type, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(username) DO UPDATE SET
			access_token = excluded.access_token,
			refresh_token = excluded.refresh_token,
			token_type = excluded.token_type,
			expires_at = excluded.expires_at,
			created_at = excluded.created_at
	`, token.Username, token.AccessToken, token.RefreshToken, token.TokenType, token.ExpiresAt, token.CreatedAt)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Get retrieves a user token (username normalized to lowercase)
func (s *TokenStore) Get(username string) *UserToken {
	normalizedUsername := strings.ToLower(username)
	s.mu.RLock()
	defer s.mu.RUnlock()
	token := s.tokens[normalizedUsername]
	if token == nil {
		return nil
	}
	copy := *token
	return &copy
}

// GetTokenForRepo returns the access token for a repository owner
// SECURITY: Also checks if token has expired
// Username is normalized to lowercase for consistent lookup
func (s *TokenStore) GetTokenForRepo(owner string) string {
	normalizedOwner := strings.ToLower(owner)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if token, ok := s.tokens[normalizedOwner]; ok {
		// Check if token has expired
		if !token.ExpiresAt.IsZero() && time.Now().After(token.ExpiresAt) {
			log.Printf("Token for %s has expired", normalizedOwner)
			return ""
		}
		return token.AccessToken
	}
	return ""
}

// Delete removes a user token (username normalized to lowercase)
func (s *TokenStore) Delete(username string) {
	normalizedUsername := strings.ToLower(username)
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.tokens, normalizedUsername)

	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := s.db.ExecContext(ctx, "DELETE FROM user_tokens WHERE username = ?", normalizedUsername)
		cancel()
		if err != nil {
			log.Printf("Warning: Failed to delete token from database: %v", err)
		}
	}
}

// List returns all usernames with tokens
func (s *TokenStore) List() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	usernames := make([]string, 0, len(s.tokens))
	for username := range s.tokens {
		usernames = append(usernames, username)
	}
	return usernames
}

// Close closes the database connection
func (s *TokenStore) Close() error {
	s.closeOnce.Do(func() {
		if s.cleanupStop != nil {
			close(s.cleanupStop)
			<-s.cleanupDone
		}
		if s.db != nil {
			s.closeErr = s.db.Close()
		}
	})
	return s.closeErr
}

// GetHook retrieves the credential selected by a webhook authorization key.
func (s *TokenStore) GetHook(ctx context.Context, key string) (*HookCredential, error) {
	if s.db == nil {
		return nil, fmt.Errorf("hook credential storage is unavailable")
	}

	var credential HookCredential
	err := s.db.QueryRowContext(ctx, `
		SELECT hook_key, secret, principal_username, scope_type, scope_name, gitea_hook_id
		FROM hook_credentials
		WHERE hook_key = ?
	`, key).Scan(
		&credential.Key,
		&credential.Secret,
		&credential.PrincipalUsername,
		&credential.ScopeType,
		&credential.ScopeName,
		&credential.GiteaHookID,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &credential, nil
}

// PutHook creates or updates the credential for a user- or organization-level hook.
func (s *TokenStore) PutHook(ctx context.Context, credential HookCredential) error {
	if s.db == nil {
		return fmt.Errorf("hook credential storage is unavailable")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO hook_credentials
			(hook_key, secret, principal_username, scope_type, scope_name, gitea_hook_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(hook_key) DO UPDATE SET
			secret = excluded.secret,
			principal_username = excluded.principal_username,
			scope_type = excluded.scope_type,
			scope_name = excluded.scope_name,
			gitea_hook_id = excluded.gitea_hook_id,
			created_at = excluded.created_at
	`,
		credential.Key,
		credential.Secret,
		credential.PrincipalUsername,
		credential.ScopeType,
		credential.ScopeName,
		credential.GiteaHookID,
		time.Now().UTC(),
	)
	return err
}

// RetireHookCredentials removes credentials belonging to a replaced Gitea
// hook. Organization authorizers are first moved to the replacement key so
// their authorization pool remains intact.
func (s *TokenStore) RetireHookCredentials(ctx context.Context, principal HookPrincipal, hookID int64, activeKey string) error {
	if s.db == nil {
		return fmt.Errorf("hook credential storage is unavailable")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if principal.ScopeType == ScopeOrganization {
		if _, err := tx.ExecContext(ctx, `
			UPDATE organization_hook_authorizers SET hook_key = ? WHERE organization_name = ?
		`, activeKey, principal.ScopeName); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM webhook_deliveries WHERE hook_key IN (
			SELECT hook_key FROM hook_credentials WHERE gitea_hook_id = ? AND scope_type = ? AND scope_name = ? AND hook_key <> ?
		)
	`, hookID, principal.ScopeType, principal.ScopeName, activeKey); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM hook_credentials WHERE gitea_hook_id = ? AND scope_type = ? AND scope_name = ? AND hook_key <> ?
	`, hookID, principal.ScopeType, principal.ScopeName, activeKey); err != nil {
		return err
	}
	return tx.Commit()
}

// PutOrganizationHookAuthorizer records every administrator who has approved
// an organization hook. Subsequent approvals do not replace prior identities.
func (s *TokenStore) PutOrganizationHookAuthorizer(ctx context.Context, organizationName, username, hookKey string) error {
	if s.db == nil {
		return fmt.Errorf("hook credential storage is unavailable")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO organization_hook_authorizers (organization_name, username, hook_key, authorized_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(organization_name, username) DO UPDATE SET
			hook_key = excluded.hook_key,
			authorized_at = excluded.authorized_at
	`, organizationName, username, hookKey, time.Now().UTC())
	return err
}

// OrganizationHookAuthorizers returns the persistent pool of administrators
// that authorized an organization hook.
func (s *TokenStore) OrganizationHookAuthorizers(ctx context.Context, organizationName string) ([]string, error) {
	if s.db == nil {
		return nil, fmt.Errorf("hook credential storage is unavailable")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT username FROM organization_hook_authorizers
		WHERE organization_name = ? COLLATE NOCASE
		ORDER BY authorized_at ASC, username ASC
	`, organizationName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var usernames []string
	for rows.Next() {
		var username string
		if err := rows.Scan(&username); err != nil {
			return nil, err
		}
		usernames = append(usernames, username)
	}
	return usernames, rows.Err()
}

// RecordDelivery records a delivery exactly once for a hook.
func (s *TokenStore) RecordDelivery(ctx context.Context, hookKey, deliveryID string, receivedAt time.Time) (bool, error) {
	if s.db == nil {
		return false, fmt.Errorf("webhook delivery storage is unavailable")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		INSERT INTO webhook_deliveries (hook_key, delivery_id, received_at)
		VALUES (?, ?, ?)
		ON CONFLICT(hook_key, delivery_id) DO NOTHING
	`, hookKey, deliveryID, receivedAt.UTC())
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return inserted == 1, nil
}

// SetRegistrationResult stores the webhook registration result for a user
// Username is normalized to lowercase
func (s *TokenStore) SetRegistrationResult(username string, result *WebhookRegistrationResult) {
	normalizedUsername := strings.ToLower(username)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registrationResults[normalizedUsername] = result
}

// GetRegistrationResult retrieves the webhook registration result for a user
// Username is normalized to lowercase
func (s *TokenStore) GetRegistrationResult(username string) *WebhookRegistrationResult {
	normalizedUsername := strings.ToLower(username)
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.registrationResults[normalizedUsername]
}

// RegisteredHookScopes reports the persisted hook registrations for a user.
// Unlike registration results, these survive a restart.
func (s *TokenStore) RegisteredHookScopes(ctx context.Context, username string) (personal bool, organizations int, err error) {
	if s.db == nil {
		return false, 0, fmt.Errorf("hook credential storage is unavailable")
	}
	err = s.db.QueryRowContext(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM hook_credentials WHERE scope_type = 'user' AND scope_name = ?1 COLLATE NOCASE),
			(SELECT COUNT(*) FROM organization_hook_authorizers WHERE username = ?1 COLLATE NOCASE)
	`, username).Scan(&personal, &organizations)
	return personal, organizations, err
}
