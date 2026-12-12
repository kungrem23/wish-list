BEGIN;

ALTER TABLE gift_photo_objects ADD COLUMN preview_bytes integer NOT NULL DEFAULT 0
    CHECK (preview_bytes >= 0 AND preview_bytes < size_bytes);

COMMIT;
