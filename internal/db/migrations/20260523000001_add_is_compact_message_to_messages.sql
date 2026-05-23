-- +goose Up
-- +goose StatementBegin
ALTER TABLE messages ADD COLUMN is_compact_message INTEGER DEFAULT 0 NOT NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE messages DROP COLUMN is_compact_message;
-- +goose StatementEnd
