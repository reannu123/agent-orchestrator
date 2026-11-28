-- +goose Up
ALTER TABLE review ADD COLUMN reviewer_account_id TEXT NOT NULL DEFAULT '';
ALTER TABLE review ADD COLUMN reviewer_bound_model TEXT NOT NULL DEFAULT '';
ALTER TABLE review ADD COLUMN reviewer_bound_effort TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE review DROP COLUMN reviewer_bound_effort;
ALTER TABLE review DROP COLUMN reviewer_bound_model;
ALTER TABLE review DROP COLUMN reviewer_account_id;
