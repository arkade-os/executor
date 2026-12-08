-- name: InsertArtifact :one
INSERT INTO artifacts (id, document) VALUES (@id, @document) RETURNING *;

-- name: CountArtifacts :one
SELECT COUNT(*) FROM artifacts;

-- name: SelectArtifact :one
SELECT * FROM artifacts WHERE id = @id;

-- name: UpsertTemplate :one
INSERT INTO templates (id, document, artifact_ids, params, type, status, failures)
VALUES (@id, @document, @artifact_ids, @params, @type, @status, @failures)
ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status, failures = EXCLUDED.failures
RETURNING *;

-- name: CountTemplates :one
SELECT COUNT(*) FROM templates;

-- name: SelectTemplate :one
SELECT * FROM templates WHERE id = @id;

-- name: ListTemplates :many
SELECT id, artifact_ids, params, type, status, failures, created_at FROM templates
WHERE @status::text = '' OR status = @status::text
ORDER BY created_at DESC, id DESC;

-- name: DeleteTemplate :one
-- no row: not found; in_use: a delegation or a stream references the template, which then stays
WITH referenced AS (
    SELECT EXISTS (SELECT 1 FROM delegations WHERE template_id = @id::text)
        OR EXISTS (SELECT 1 FROM streams WHERE template_id = @id::text) AS in_use
), deleted AS (
    DELETE FROM templates WHERE templates.id = @id::text AND NOT (SELECT in_use FROM referenced)
)
SELECT referenced.in_use::boolean FROM templates, referenced WHERE templates.id = @id::text;

-- name: ListArtifacts :many
SELECT id, created_at FROM artifacts ORDER BY created_at DESC, id DESC;

-- name: DeleteArtifact :one
-- no row: not found; in_use: a template references the artifact, which then stays
WITH referenced AS (
    SELECT EXISTS (SELECT 1 FROM templates WHERE @id::text = ANY (artifact_ids)) AS in_use
), deleted AS (
    DELETE FROM artifacts WHERE artifacts.id = @id::text AND NOT (SELECT in_use FROM referenced)
)
SELECT referenced.in_use::boolean FROM artifacts, referenced WHERE artifacts.id = @id::text;

-- name: InsertDelegation :one
INSERT INTO delegations (fingerprint, template_id, variables, inputs, stream_id, expires_at)
VALUES (@fingerprint, @template_id, @variables, @inputs, @stream_id, @expires_at)
RETURNING *;

-- name: SelectDelegation :one
SELECT * FROM delegations WHERE id = @id;

-- name: SelectDelegationByAddress :one
SELECT * FROM delegations
WHERE EXISTS (
    SELECT 1 FROM claims
    WHERE claims.delegation_id = delegations.id
      AND claims.address = sqlc.arg(address) AND claims.address <> ''
)
ORDER BY (status = 'active') DESC, delegations.id DESC LIMIT 1;

-- name: SelectDelegationByFingerprint :one
SELECT * FROM delegations
WHERE fingerprint = @fingerprint
  AND jsonb_path_query_array(inputs, '$[*].Script') = @scripts::jsonb
ORDER BY id DESC LIMIT 1;

-- name: CountActiveDelegations :one
SELECT COUNT(*) FILTER (WHERE stream_id IS NULL) AS clients, COUNT(*) FILTER (WHERE stream_id IS NOT NULL) AS spawned
FROM delegations WHERE status = 'active';

-- name: CountDelegationUsage :one
SELECT COUNT(*) FILTER (WHERE d.stream_id IS NULL) AS clients, COUNT(*) FILTER (WHERE d.stream_id IS NOT NULL) AS spawned,
    COUNT(*) FILTER (WHERE d.stream_id IS NULL AND h.present) AS clients_holding_coin,
    COUNT(*) FILTER (WHERE d.stream_id IS NULL AND h.delegation_id IS NULL) AS clients_never_funded
FROM delegations d
LEFT JOIN (SELECT delegation_id, bool_or(status = 'present') AS present FROM coins GROUP BY delegation_id) h ON h.delegation_id = d.id
WHERE d.status = 'active';

-- name: PruneDelegations :execrows
DELETE FROM delegations
WHERE stream_id IS NOT NULL AND status = 'expired' AND expires_at <= @before::timestamptz;

-- name: PruneIdleDelegations :execrows
DELETE FROM delegations d
WHERE d.stream_id IS NULL AND d.status = 'expired' AND d.updated_at <= @before::timestamptz
  AND NOT EXISTS (SELECT 1 FROM coins c WHERE c.delegation_id = d.id)
  AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.delegation_id = d.id);

-- name: UpdateDelegationStatus :execrows
UPDATE delegations SET status = @status, updated_at = now() WHERE id = @id;

-- name: ExpireDelegations :many
UPDATE delegations SET status = 'expired', updated_at = now()
WHERE status = 'active' AND expires_at IS NOT NULL AND expires_at <= @before::timestamptz
RETURNING *;

-- name: ExpireIdleDelegations :many
UPDATE delegations SET status = 'expired', updated_at = now()
WHERE status = 'active' AND id IN (
    SELECT d.id FROM delegations d
    WHERE d.status = 'active' AND d.stream_id IS NULL AND d.created_at <= @registered_before::timestamptz
      AND NOT EXISTS (SELECT 1 FROM coins c WHERE c.delegation_id = d.id)
      AND NOT EXISTS (
          SELECT 1 FROM claims JOIN coins c ON c.script = claims.script AND c.onchain = claims.onchain
          WHERE claims.delegation_id = d.id AND c.status = 'present'
      )
    ORDER BY d.id
    LIMIT @max_count::int
    FOR UPDATE SKIP LOCKED
)
RETURNING *;

-- name: EvictIdleDelegations :many
DELETE FROM delegations
WHERE id IN (
    SELECT d.id FROM delegations d
    WHERE d.status = 'active' AND d.stream_id IS NULL AND d.created_at <= @registered_before::timestamptz
      AND NOT EXISTS (SELECT 1 FROM coins c WHERE c.delegation_id = d.id)
      AND NOT EXISTS (
          SELECT 1 FROM claims JOIN coins c ON c.script = claims.script AND c.onchain = claims.onchain
          WHERE claims.delegation_id = d.id AND c.status = 'present'
      )
      AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.delegation_id = d.id)
    ORDER BY d.id
    LIMIT @max_count::int
    FOR UPDATE SKIP LOCKED
)
RETURNING *;

-- name: LockDelegation :one
-- a delete of the delegation waits for the transaction to end; no row when it is already gone
SELECT id FROM delegations WHERE id = @id FOR KEY SHARE;

-- name: ExpireSettledDelegations :many
UPDATE delegations SET status = 'expired', updated_at = now()
WHERE status = 'active' AND id IN (
    SELECT d.id FROM delegations d
    WHERE d.status = 'active' AND d.stream_id IS NOT NULL AND d.updated_at <= @quiet_since::timestamptz
      AND NOT EXISTS (
          SELECT 1 FROM coins c WHERE c.delegation_id = d.id
            AND (c.status = 'present' OR c.updated_at > @quiet_since::timestamptz)
      )
      AND NOT EXISTS (
          SELECT 1 FROM claims JOIN coins c ON c.script = claims.script AND c.onchain = claims.onchain
          WHERE claims.delegation_id = d.id AND c.status = 'present'
      )
    LIMIT @max_count::int
    FOR UPDATE SKIP LOCKED
)
RETURNING *;

-- name: ListDelegations :many
SELECT * FROM delegations
WHERE (@status::text = '' OR status = @status::text)
  AND (@cursor::bigint = 0 OR id < @cursor::bigint)
ORDER BY id DESC
LIMIT @max_count::int;

-- name: ListDelegationSummaries :many
-- delegations holding present coins come first by their earliest due, then those holding none by id;
-- skip_held says the page starts among the latter, idle_after is the id it starts after; no coins is next_due at the epoch
WITH held AS (
    SELECT delegation_id, COUNT(*) AS coins, SUM(amount)::bigint AS amount, MIN(COALESCE(due, created_at))::timestamptz AS next_due
    FROM coins WHERE status = 'present' GROUP BY delegation_id
), with_coins AS (
    SELECT d.id, h.coins, h.amount, h.next_due FROM held h JOIN delegations d ON d.id = h.delegation_id
    WHERE NOT @skip_held::boolean AND (@status::text = '' OR d.status = @status::text)
      AND (@stream_id::bigint = 0 OR d.stream_id = @stream_id::bigint) AND (@template_id::text = '' OR d.template_id = @template_id::text)
      AND (h.next_due, d.id) > (@after_due::timestamptz, @after_id::bigint)
    ORDER BY h.next_due, d.id
    LIMIT @max_count::int
), idle AS (
    SELECT d.id, 0::bigint AS coins, 0::bigint AS amount, NULL::timestamptz AS next_due FROM delegations d
    WHERE d.id > @idle_after::bigint AND (@status::text = '' OR d.status = @status::text)
      AND (@stream_id::bigint = 0 OR d.stream_id = @stream_id::bigint) AND (@template_id::text = '' OR d.template_id = @template_id::text)
      AND NOT EXISTS (SELECT 1 FROM coins c WHERE c.delegation_id = d.id AND c.status = 'present')
    ORDER BY d.id
    LIMIT @max_count::int
), page AS (
    SELECT * FROM with_coins UNION ALL SELECT * FROM idle
    ORDER BY next_due NULLS LAST, id
    LIMIT @max_count::int
)
SELECT d.id, d.fingerprint, d.template_id, d.variables, d.inputs, d.stream_id, d.expires_at, d.status,
    d.created_at, d.updated_at, page.coins, page.amount, COALESCE(page.next_due, 'epoch'::timestamptz)::timestamptz AS next_due,
    COALESCE((SELECT a.status FROM attempts a WHERE a.delegation_id = d.id ORDER BY a.id DESC LIMIT 1), '')::text AS last_attempt
FROM page JOIN delegations d ON d.id = page.id
ORDER BY page.next_due NULLS LAST, d.id;

-- name: InsertStream :one
-- the stream of the same template and variables is returned as it is
WITH inserted AS (
    INSERT INTO streams (template_id, variables)
    VALUES (@template_id, @variables)
    ON CONFLICT (template_id, variables) DO NOTHING
    RETURNING *
)
SELECT * FROM inserted UNION ALL (SELECT * FROM streams WHERE template_id = @template_id AND variables = @variables) LIMIT 1;

-- name: SelectStream :one
SELECT * FROM streams WHERE id = @id;

-- name: ListStreams :many
SELECT * FROM streams WHERE @status::text = '' OR status = @status::text ORDER BY id;

-- name: ListSpawned :many
SELECT stream_id::bigint AS stream_id, COUNT(*)::bigint AS spawned, COUNT(*) FILTER (WHERE status = 'active')::bigint AS active,
    MAX(created_at)::timestamptz AS last_at
FROM delegations WHERE stream_id IS NOT NULL GROUP BY stream_id;

-- name: UpdateStreamStatus :execrows
UPDATE streams SET status = @status WHERE id = @id;

-- name: SelectCoinOnchain :one
SELECT onchain FROM coins WHERE outpoint = @outpoint;

-- name: UpsertCoin :exec
INSERT INTO coins (outpoint, delegation_id, input, script, amount, expiry, created_at, due, status, spent_by, onchain, height, confirmations, confirmed_mtp)
VALUES (@outpoint, @delegation_id, @input, @script, @amount, @expiry, @created_at, @due, @status, @spent_by, @onchain, @height, @confirmations, @confirmed_mtp)
ON CONFLICT (outpoint) DO UPDATE SET
    delegation_id = EXCLUDED.delegation_id, input = EXCLUDED.input, amount = EXCLUDED.amount, expiry = EXCLUDED.expiry, created_at = EXCLUDED.created_at, due = EXCLUDED.due,
    status = EXCLUDED.status, spent_by = EXCLUDED.spent_by, height = EXCLUDED.height,
    confirmations = EXCLUDED.confirmations, confirmed_mtp = EXCLUDED.confirmed_mtp, updated_at = now();

-- name: ListCoinsByDelegation :many
SELECT * FROM coins WHERE delegation_id = @delegation_id ORDER BY created_at, outpoint;

-- name: ListCoinsAtScripts :many
SELECT * FROM coins WHERE script = ANY (@scripts::text[]) AND status = 'present' ORDER BY created_at, outpoint;

-- name: ListOnchainCoins :many
SELECT coins.* FROM coins JOIN delegations ON delegations.id = coins.delegation_id
WHERE coins.status = 'present' AND coins.onchain AND delegations.status = 'active';

-- name: ListStrandedScripts :many
SELECT DISTINCT coins.script FROM coins JOIN delegations ON delegations.id = coins.delegation_id
WHERE coins.status = 'present' AND delegations.status <> 'active' AND EXISTS (
    SELECT 1 FROM claims JOIN delegations a ON a.id = claims.delegation_id
    WHERE claims.script = coins.script AND claims.onchain = coins.onchain AND a.status = 'active'
);

-- name: HoldCoins :exec
UPDATE coins SET held = true, updated_at = now() WHERE outpoint = ANY (@outpoints::text[]);

-- name: ReleaseCoins :exec
UPDATE coins SET held = false, retry_at = GREATEST(retry_at, @retry_at), updated_at = now() WHERE outpoint = ANY (@outpoints::text[]);

-- name: ResetHolds :exec
-- the coins held are those of the pending attempts; only the rows that disagree change
UPDATE coins SET held = NOT held, updated_at = now()
WHERE held <> EXISTS (
    SELECT 1 FROM attempts WHERE attempts.status NOT IN ('succeeded', 'failed') AND coins.outpoint = ANY (attempts.coins)
);

-- name: ListReadyCoins :many
WITH params AS (
    SELECT @now::timestamptz AS now, @median_time::bigint AS median_time, @height::bigint AS tip
), eligible AS (
    SELECT coins.outpoint, coins.delegation_id, coins.input, coins.created_at
    FROM coins
    JOIN claims ON claims.delegation_id = coins.delegation_id AND claims.input = coins.input
    JOIN delegations ON delegations.id = coins.delegation_id
    CROSS JOIN params
    WHERE coins.status = 'present' AND NOT coins.held AND coins.ready_at <= params.now
      AND delegations.status = 'active'
      AND CASE WHEN claims.locktime >= 500000000 THEN claims.locktime < params.median_time ELSE claims.locktime <= params.tip END
      AND CASE WHEN claims.tx_locktime >= 500000000 THEN claims.tx_locktime < params.median_time ELSE claims.tx_locktime <= params.tip END
      AND (
        (claims.sequence & 2147483648::bigint) <> 0
        OR ((claims.sequence & 4194304) = 0 AND coins.height > 0 AND (params.tip + 1 - coins.height) >= (claims.sequence & 65535))
        OR ((claims.sequence & 4194304) <> 0 AND coins.confirmed_mtp IS NOT NULL AND params.median_time >= EXTRACT(EPOCH FROM coins.confirmed_mtp)::bigint + (claims.sequence & 65535) * 512)
      )
      AND NOT EXISTS (SELECT 1 FROM coins h WHERE h.delegation_id = coins.delegation_id AND h.status = 'present' AND h.held)
), backed_off AS (
    SELECT DISTINCT tuple_backoff.delegation_id, unnest(tuple_backoff.coins) AS outpoint
    FROM tuple_backoff CROSS JOIN params
    WHERE tuple_backoff.retry_at > params.now
), ranked AS (
    SELECT eligible.*, row_number() OVER (
        PARTITION BY eligible.delegation_id, eligible.input
        ORDER BY backed_off.outpoint IS NOT NULL, eligible.created_at, eligible.outpoint
    ) AS n
    FROM eligible
    LEFT JOIN backed_off ON backed_off.delegation_id = eligible.delegation_id AND backed_off.outpoint = eligible.outpoint
), complete AS (
    SELECT delegation_id FROM ranked WHERE n = 1 GROUP BY delegation_id
    HAVING count(*) = (SELECT count(*) FROM claims WHERE claims.delegation_id = ranked.delegation_id)
)
SELECT coins.* FROM coins
JOIN ranked ON ranked.outpoint = coins.outpoint
WHERE ranked.n <= @per_input::int AND coins.delegation_id IN (SELECT delegation_id FROM complete)
ORDER BY coins.delegation_id, coins.input, ranked.n;

-- name: NextReadyAt :one
-- the earliest time after now a coin ListReadyCoins would consider becomes ready; no row when none will
WITH params AS (
    SELECT @now::timestamptz AS now, @median_time::bigint AS median_time, @height::bigint AS tip
)
SELECT coins.ready_at
FROM coins
JOIN claims ON claims.delegation_id = coins.delegation_id AND claims.input = coins.input
JOIN delegations ON delegations.id = coins.delegation_id
CROSS JOIN params
WHERE coins.status = 'present' AND NOT coins.held AND coins.ready_at > params.now AND delegations.status = 'active'
  AND CASE WHEN claims.locktime >= 500000000 THEN claims.locktime < params.median_time ELSE claims.locktime <= params.tip END
  AND CASE WHEN claims.tx_locktime >= 500000000 THEN claims.tx_locktime < params.median_time ELSE claims.tx_locktime <= params.tip END
  AND (
    (claims.sequence & 2147483648::bigint) <> 0
    OR ((claims.sequence & 4194304) = 0 AND coins.height > 0 AND (params.tip + 1 - coins.height) >= (claims.sequence & 65535))
    OR ((claims.sequence & 4194304) <> 0 AND coins.confirmed_mtp IS NOT NULL AND params.median_time >= EXTRACT(EPOCH FROM coins.confirmed_mtp)::bigint + (claims.sequence & 65535) * 512)
  )
  AND NOT EXISTS (SELECT 1 FROM coins h WHERE h.delegation_id = coins.delegation_id AND h.status = 'present' AND h.held)
ORDER BY coins.ready_at
LIMIT 1;

-- name: TotalPresentCoins :one
SELECT count(*)::int AS coins, coalesce(sum(coins.amount), 0)::bigint AS amount
FROM coins JOIN delegations ON delegations.id = coins.delegation_id
WHERE coins.status = 'present' AND delegations.status = 'active';

-- name: InsertClaim :exec
INSERT INTO claims (delegation_id, input, script, onchain, locktime, address, sequence, tx_locktime)
VALUES (@delegation_id, @input, @script, @onchain, @locktime, @address, @sequence, @tx_locktime);

-- name: ListClaimsAtScripts :many
SELECT claims.script, claims.delegation_id, claims.input, claims.onchain, claims.locktime,
    claims.address, claims.sequence, claims.tx_locktime,
    (delegations.stream_id IS NOT NULL)::boolean AS spawned
FROM claims JOIN delegations ON delegations.id = claims.delegation_id
WHERE claims.script = ANY (@scripts::text[]) AND delegations.status = 'active'
ORDER BY claims.delegation_id, claims.input;

-- name: ListActiveBackoffs :many
SELECT delegation_id, coins FROM tuple_backoff WHERE retry_at > @now::timestamptz;

-- name: UpsertTupleBackoff :exec
INSERT INTO tuple_backoff (delegation_id, coins, retry_at)
VALUES (@delegation_id, @coins::text[], @retry_at)
ON CONFLICT (delegation_id, coins) DO UPDATE SET retry_at = EXCLUDED.retry_at;

-- name: DeleteBackoffsForOutpoint :exec
DELETE FROM tuple_backoff WHERE @outpoint::text = ANY (coins);

-- name: DeleteBackoffsForDelegation :exec
DELETE FROM tuple_backoff WHERE delegation_id = @delegation_id;

-- name: NextBackoffAt :one
SELECT retry_at FROM tuple_backoff WHERE retry_at > @now::timestamptz ORDER BY retry_at LIMIT 1;

-- name: ListWatchedScripts :many
SELECT DISTINCT claims.script
FROM claims JOIN delegations ON delegations.id = claims.delegation_id
WHERE delegations.status = 'active' AND claims.onchain = @onchain
ORDER BY claims.script;

-- name: GetWatchedStatus :one
SELECT coalesce((SELECT status FROM script_status WHERE script_status.script = @script), '')::text AS status,
    EXISTS (
        SELECT 1 FROM claims JOIN delegations ON delegations.id = claims.delegation_id
        WHERE claims.script = @script AND claims.onchain AND delegations.status = 'active'
    ) AS watched;

-- name: UpsertScriptStatus :exec
INSERT INTO script_status (script, status) VALUES (@script, @status)
ON CONFLICT (script) DO UPDATE SET status = EXCLUDED.status, updated_at = now();

-- name: InsertAttempt :one
INSERT INTO attempts (delegation_id, coins, txs, status, error)
VALUES (@delegation_id, @coins, @txs, @status, @error)
RETURNING *;

-- name: UpdateAttempt :execrows
UPDATE attempts SET txs = @txs, status = @status, error = @error, updated_at = now() WHERE id = @id;

-- name: ListPendingAttempts :many
SELECT * FROM attempts WHERE status NOT IN ('succeeded', 'failed') ORDER BY id;

-- name: ListAttemptsByDelegation :many
SELECT * FROM attempts
WHERE delegation_id = @delegation_id AND (@cursor::bigint = 0 OR id < @cursor::bigint)
ORDER BY id DESC
LIMIT @max_count::int;
