package login

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/audit"
)

// Store is the Postgres repository for core.login_links, core.login_requests
// and core.sessions. Times are the database's, so every Synapse process agrees.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// allow records a link request unless the address or the IP address has
// reached its limit within the window. Refused requests aren't recorded, so a
// flood can't keep an address locked out for longer than the window.
func (s *Store) allow(ctx context.Context, email, ip string, perEmail, perIP int, window time.Duration) (bool, error) {
	var ok bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One request per address at a time, so concurrent requests can't all pass the count.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('synapse-login:' || $1))`, email); err != nil {
			return err
		}
		var byEmail, byIP int
		err := tx.QueryRow(ctx, `SELECT
			  (SELECT count(*) FROM core.login_requests WHERE email = $1 AND at > now() - make_interval(secs => $3)),
			  (SELECT count(*) FROM core.login_requests WHERE ip = $2 AND at > now() - make_interval(secs => $3))`,
			email, ip, window.Seconds()).Scan(&byEmail, &byIP)
		if err != nil {
			return err
		}
		if byEmail >= perEmail || byIP >= perIP {
			return nil
		}
		ok = true
		_, err = tx.Exec(ctx, `INSERT INTO core.login_requests (email, ip) VALUES ($1, $2)`, email, ip)
		return err
	})
	return ok, err
}

// cleanup deletes request records older than a day, and links and sessions
// that expired more than a day ago.
func (s *Store) cleanup(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
		WITH r AS (DELETE FROM core.login_requests WHERE at < now() - interval '1 day'),
		     l AS (DELETE FROM core.login_links WHERE expires_at < now() - interval '1 day')
		DELETE FROM core.sessions WHERE expires_at < now() - interval '1 day'`)
	return err
}

func (s *Store) createLink(ctx context.Context, hash []byte, userID uuid.UUID, ttl time.Duration) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO core.login_links (token_hash, user_id, expires_at) VALUES ($1, $2, now() + make_interval(secs => $3))`,
		hash, userID, ttl.Seconds())
	return err
}

// useLink marks the link used and starts a session for its user, in one
// transaction. It fails with ErrInvalidLink if the link is unknown, used,
// expired, or its user is disabled.
func (s *Store) useLink(ctx context.Context, linkHash, sessionHash []byte, idle, max time.Duration) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var userID uuid.UUID
		var email string
		err := tx.QueryRow(ctx, `
			UPDATE core.login_links l SET used_at = now()
			FROM core.users u
			WHERE l.token_hash = $1 AND l.used_at IS NULL AND l.expires_at > now()
			  AND u.id = l.user_id AND u.disabled_at IS NULL
			RETURNING l.user_id, u.email`, linkHash).Scan(&userID, &email)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidLink
		}
		if err != nil {
			return err
		}
		if err := startSession(ctx, tx, sessionHash, userID, idle, max); err != nil {
			return err
		}
		return audit.Record(audit.AsUser(ctx, userID, email), tx, audit.Entry{Action: audit.LoginSucceeded,
			Target: userTarget(userID, email), Details: map[string]any{"method": "email_link"}})
	})
}

func startSession(ctx context.Context, tx pgx.Tx, hash []byte, userID uuid.UUID, idle, max time.Duration) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO core.sessions (id_hash, user_id, expires_at, max_expires_at)
		VALUES ($1, $2, now() + make_interval(secs => $3), now() + make_interval(secs => $4))`,
		hash, userID, idle.Seconds(), max.Seconds())
	return err
}

func userTarget(id uuid.UUID, email string) audit.Target {
	return audit.Target{Type: "user", ID: id.String(), Label: email}
}

// linkFailed records a sign-in link that didn't work, with the user it was
// for when the link is known (used, expired, or the user is disabled).
func (s *Store) linkFailed(ctx context.Context, linkHash []byte) error {
	e := audit.Entry{Action: audit.LoginFailed, Details: map[string]any{"method": "email_link"}}
	var id uuid.UUID
	var email string
	err := s.pool.QueryRow(ctx, `SELECT u.id, u.email FROM core.login_links l JOIN core.users u ON u.id = l.user_id
		WHERE l.token_hash = $1`, linkHash).Scan(&id, &email)
	switch {
	case err == nil:
		e.Target = userTarget(id, email)
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	return audit.Record(ctx, s.pool, e)
}

// touch returns the session's user and moves its expiry forward, never past
// its maximum. Expired sessions and those of disabled users are not found.
func (s *Store) touch(ctx context.Context, hash []byte, idle time.Duration) (Session, error) {
	rows, _ := s.pool.Query(ctx, `
		UPDATE core.sessions s
		SET last_seen_at = now(), expires_at = least(now() + make_interval(secs => $2), s.max_expires_at)
		FROM core.users u
		WHERE s.id_hash = $1 AND s.expires_at > now() AND u.id = s.user_id AND u.disabled_at IS NULL
		RETURNING u.id, u.email, u.name, u.platform_admin`, hash, idle.Seconds())
	sess, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Session])
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNoSession
	}
	return sess, err
}

func (s *Store) deleteSession(ctx context.Context, hash []byte) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var id uuid.UUID
		var email string
		err := tx.QueryRow(ctx, `DELETE FROM core.sessions s USING core.users u WHERE s.id_hash = $1 AND u.id = s.user_id
			RETURNING u.id, u.email`, hash).Scan(&id, &email)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return audit.Record(audit.AsUser(ctx, id, email), tx, audit.Entry{Action: audit.Logout, Target: userTarget(id, email)})
	})
}
