package login

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
		err := tx.QueryRow(ctx, `
			UPDATE core.login_links l SET used_at = now()
			FROM core.users u
			WHERE l.token_hash = $1 AND l.used_at IS NULL AND l.expires_at > now()
			  AND u.id = l.user_id AND u.disabled_at IS NULL
			RETURNING l.user_id`, linkHash).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidLink
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO core.sessions (id_hash, user_id, expires_at, max_expires_at)
			VALUES ($1, $2, now() + make_interval(secs => $3), now() + make_interval(secs => $4))`,
			sessionHash, userID, idle.Seconds(), max.Seconds())
		return err
	})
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
	_, err := s.pool.Exec(ctx, `DELETE FROM core.sessions WHERE id_hash = $1`, hash)
	return err
}
