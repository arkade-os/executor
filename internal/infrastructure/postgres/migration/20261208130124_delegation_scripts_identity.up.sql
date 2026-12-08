DROP INDEX IF EXISTS delegations_active_fingerprint_idx;
CREATE UNIQUE INDEX delegations_active_scripts_idx ON delegations (fingerprint, (jsonb_path_query_array(inputs, '$[*].Script'))) WHERE status = 'active';
