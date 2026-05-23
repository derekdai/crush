-- +goose Up
-- +goose StatementBegin
ALTER TABLE sessions ADD COLUMN compaction_message_id TEXT;
ALTER TABLE sessions ADD COLUMN compact_snapshot TEXT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE sessions DROP COLUMN compaction_message_id;
ALTER TABLE sessions DROP COLUMN compact_snapshot;
-- +goose StatementEnd
