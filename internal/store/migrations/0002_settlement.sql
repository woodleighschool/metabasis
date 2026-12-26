-- +goose Up
ALTER TABLE reconciliation_state ADD COLUMN managed_identity TEXT NOT NULL DEFAULT '';
CREATE INDEX reconciliation_state_identity_idx ON reconciliation_state (managed_identity)
    WHERE managed_identity <> '';

-- Older runs knew only the webhook subject. Keep unfinished work reachable
-- until the next successful lookup supplies the directory object's ID.
-- A reassignment can leave a former subject with a transition but no intents.
UPDATE reconciliation_state AS r
SET managed_identity = subject
WHERE last_attempt_at IS NOT NULL
  AND (next_transition_at IS NOT NULL
       OR (next_retry_at IS NOT NULL AND EXISTS (SELECT 1 FROM intents WHERE subject = r.subject)));

-- +goose Down
ALTER TABLE reconciliation_state DROP COLUMN managed_identity;
