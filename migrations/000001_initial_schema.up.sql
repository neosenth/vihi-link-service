-- Share links: short code -> video_id for redirect and stats
CREATE TABLE IF NOT EXISTS share_links (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    video_id UUID NOT NULL,
    code VARCHAR(32) NOT NULL UNIQUE,
    created_by_user_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_share_links_code ON share_links(code);
CREATE INDEX IF NOT EXISTS idx_share_links_video_id ON share_links(video_id);

-- Click events for analytics (minimal PII; consider retention policy)
CREATE TABLE IF NOT EXISTS share_link_clicks (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    share_link_id UUID NOT NULL REFERENCES share_links(id) ON DELETE CASCADE,
    clicked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    referrer TEXT,
    user_agent_hash VARCHAR(64),
    region VARCHAR(32)
);

CREATE INDEX IF NOT EXISTS idx_share_link_clicks_share_link_id ON share_link_clicks(share_link_id);
CREATE INDEX IF NOT EXISTS idx_share_link_clicks_clicked_at ON share_link_clicks(clicked_at);
