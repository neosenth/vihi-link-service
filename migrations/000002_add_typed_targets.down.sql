DROP INDEX IF EXISTS idx_share_links_target;

ALTER TABLE share_links
    DROP CONSTRAINT IF EXISTS share_links_target_type_check;

DELETE FROM share_links
WHERE target_type = 'profile';

UPDATE share_links
SET content_id = target_id::uuid
WHERE target_type = 'content'
  AND content_id IS NULL
  AND target_id ~* '^[0-9a-f-]{36}$';

ALTER TABLE share_links
    ALTER COLUMN content_id SET NOT NULL,
    DROP COLUMN IF EXISTS target_id,
    DROP COLUMN IF EXISTS target_type;
