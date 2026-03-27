package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ShareLink represents a short link record.
type ShareLink struct {
	ID              uuid.UUID
	ContentID       uuid.UUID
	Code            string
	CreatedByUserID *uuid.UUID
	CreatedAt       time.Time
}

// ShareLinkClick is a click event for analytics.
type ShareLinkClick struct {
	ID            uuid.UUID
	ShareLinkID   uuid.UUID
	ClickedAt     time.Time
	Referrer      *string
	UserAgentHash *string
	Region        *string
}

// Repository handles share_links and share_link_clicks.
type Repository struct {
	pool *pgxpool.Pool
}

// New creates a new repository.
func New(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// Create inserts a new share link and returns it. Code must be unique.
func (r *Repository) Create(ctx context.Context, contentID uuid.UUID, code string, createdByUserID *uuid.UUID) (*ShareLink, error) {
	row := r.pool.QueryRow(ctx, `
		INSERT INTO share_links (content_id, code, created_by_user_id)
		VALUES ($1, $2, $3)
		RETURNING id, content_id, code, created_by_user_id, created_at
	`, contentID, code, createdByUserID)
	var s ShareLink
	err := row.Scan(&s.ID, &s.ContentID, &s.Code, &s.CreatedByUserID, &s.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// GetByCode returns the share link for the given code, or nil if not found.
func (r *Repository) GetByCode(ctx context.Context, code string) (*ShareLink, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT id, content_id, code, created_by_user_id, created_at
		FROM share_links
		WHERE code = $1
	`, code)
	var s ShareLink
	err := row.Scan(&s.ID, &s.ContentID, &s.Code, &s.CreatedByUserID, &s.CreatedAt)
	if err != nil {
		if isNoRows(err) {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// RecordClick inserts a click event for the share link.
func (r *Repository) RecordClick(ctx context.Context, shareLinkID uuid.UUID, referrer, userAgentHash, region *string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO share_link_clicks (share_link_id, referrer, user_agent_hash, region)
		VALUES ($1, $2, $3, $4)
	`, shareLinkID, referrer, userAgentHash, region)
	return err
}
