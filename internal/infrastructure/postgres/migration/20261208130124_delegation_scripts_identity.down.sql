DROP INDEX IF EXISTS delegations_active_scripts_idx;
CREATE UNIQUE INDEX delegations_active_fingerprint_idx ON delegations (fingerprint) WHERE status = 'active';
