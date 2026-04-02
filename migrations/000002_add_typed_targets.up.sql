ALTER TABLE share_links
    ADD COLUMN IF NOT EXISTS target_type VARCHAR(16),
    ADD COLUMN IF NOT EXISTS target_id VARCHAR(64);

UPDATE share_links
SET target_type = 'content',
    target_id = content_id::text
WHERE target_type IS NULL
   OR target_id IS NULL;

ALTER TABLE share_links
    ALTER COLUMN content_id DROP NOT NULL,
    ALTER COLUMN target_type SET NOT NULL,
    ALTER COLUMN target_id SET NOT NULL;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conname = 'share_links_target_type_check'
    ) THEN
        ALTER TABLE share_links
            ADD CONSTRAINT share_links_target_type_check
            CHECK (target_type IN ('content', 'profile'));
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_share_links_target
    ON share_links(target_type, target_id);
