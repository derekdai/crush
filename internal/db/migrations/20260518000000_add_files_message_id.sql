-- +goose Up
-- +goose StatementBegin
ALTER TABLE files ADD COLUMN message_id TEXT DEFAULT NULL;
ALTER TABLE files ADD COLUMN is_new INTEGER NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_files_message_id ON files (message_id);
CREATE INDEX IF NOT EXISTS idx_files_is_new ON files (is_new);

-- Update existing files: mark files with version=0 as is_new=1 (created in session)
UPDATE files SET is_new = 1 WHERE version = 0;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_files_is_new;
DROP INDEX IF EXISTS idx_files_message_id;

-- SQLite doesn't support DROP COLUMN directly in older versions.
-- We need to rebuild the table.
CREATE TABLE files_backup (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    path TEXT NOT NULL,
    content TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions (id) ON DELETE CASCADE,
    UNIQUE(path, session_id, version)
);

INSERT INTO files_backup (id, session_id, path, content, version, created_at, updated_at)
    SELECT id, session_id, path, content, version, created_at, updated_at FROM files;

DROP TABLE files;
ALTER TABLE files_backup RENAME TO files;

CREATE INDEX IF NOT EXISTS idx_files_session_id ON files (session_id);
CREATE INDEX IF NOT EXISTS idx_files_path ON files (path);

CREATE TRIGGER IF NOT EXISTS update_files_updated_at
AFTER UPDATE ON files
BEGIN
UPDATE files SET updated_at = strftime('%s', 'now')
WHERE id = new.id;
END;
-- +goose StatementEnd