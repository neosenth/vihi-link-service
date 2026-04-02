package repository

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ShareLink represents a short link record.
type ShareLink struct {
	ID              uuid.UUID
	ContentID       *uuid.UUID
	TargetType      string
	TargetID        string
	Code            string
	CreatedByUserID *uuid.UUID
	CreatedAt       time.Time
}

const (
	TargetTypeContent = "content"
	TargetTypeProfile = "profile"
)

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
func (r *Repository) Create(ctx context.Context, targetType string, targetID uuid.UUID, code string, createdByUserID *uuid.UUID) (*ShareLink, error) {
	targetType = normalizeTargetType(targetType)
	var contentID *uuid.UUID
	if targetType == TargetTypeContent {
		contentID = &targetID
	}
	row := r.pool.QueryRow(ctx, `
		INSERT INTO share_links (content_id, target_type, target_id, code, created_by_user_id)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, content_id::text, target_type, target_id, code, created_by_user_id, created_at
	`, contentID, targetType, targetID.String(), code, createdByUserID)
	s, err := scanShareLink(row)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// GetByCode returns the share link for the given code, or nil if not found.
func (r *Repository) GetByCode(ctx context.Context, code string) (*ShareLink, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT id,
		       content_id::text,
		       COALESCE(NULLIF(target_type, ''), 'content'),
		       COALESCE(NULLIF(target_id, ''), content_id::text),
		       code,
		       created_by_user_id,
		       created_at
		FROM share_links
		WHERE code = $1
	`, code)
	s, err := scanShareLink(row)
	if err != nil {
		if isNoRows(err) {
			return nil, nil
		}
		return nil, err
	}
	return s, nil
}

// RecordClick inserts a click event for the share link.
func (r *Repository) RecordClick(ctx context.Context, shareLinkID uuid.UUID, referrer, userAgentHash, region *string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO share_link_clicks (share_link_id, referrer, user_agent_hash, region)
		VALUES ($1, $2, $3, $4)
	`, shareLinkID, referrer, userAgentHash, region)
	return err
}

type scanner interface {
	Scan(dest ...interface{}) error
}

func scanShareLink(row scanner) (*ShareLink, error) {
	var s ShareLink
	var contentIDText *string
	err := row.Scan(&s.ID, &contentIDText, &s.TargetType, &s.TargetID, &s.Code, &s.CreatedByUserID, &s.CreatedAt)
	if err != nil {
		return nil, err
	}
	s.TargetType = normalizeTargetType(s.TargetType)
	s.TargetID = strings.TrimSpace(s.TargetID)
	if contentIDText != nil && strings.TrimSpace(*contentIDText) != "" {
		if parsed, parseErr := uuid.Parse(strings.TrimSpace(*contentIDText)); parseErr == nil {
			s.ContentID = &parsed
		}
	}
	if s.TargetID == "" && s.ContentID != nil {
		s.TargetID = s.ContentID.String()
	}
	return &s, nil
}

func normalizeTargetType(targetType string) string {
	switch strings.TrimSpace(targetType) {
	case TargetTypeProfile:
		return TargetTypeProfile
	default:
		return TargetTypeContent
	}
}
