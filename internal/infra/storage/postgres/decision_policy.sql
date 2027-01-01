-- Runtime reload can change decision profiles and Codex destination
-- enrollment. The controller role must not be able to write node, repository,
-- credential, or collaboration authorization through this function.
CREATE OR REPLACE FUNCTION ato_cluster.reload_decision_policy(expected text, candidate text, digest text)
RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog
AS $$
DECLARE
    old_policy jsonb;
    new_policy jsonb := candidate::jsonb;
    old_principals jsonb;
    new_principals jsonb;
BEGIN
    IF expected IS NULL OR candidate IS NULL OR digest IS NULL OR
       digest <> encode(sha256(convert_to(candidate, 'UTF8')), 'hex') THEN
        RETURN false;
    END IF;

    PERFORM pg_advisory_xact_lock(817263020::bigint);
    SELECT policy INTO old_policy FROM ato_cluster.meta
        WHERE singleton AND policy_sha256 = expected FOR UPDATE;
    IF NOT FOUND OR (old_policy - 'principals') IS DISTINCT FROM (new_policy - 'principals') THEN
        RETURN false;
    END IF;

    SELECT jsonb_object_agg(key, value - 'codex_target_sha256' - 'tool_profile')
        INTO old_principals FROM jsonb_each(old_policy->'principals');
    SELECT jsonb_object_agg(key, value - 'codex_target_sha256' - 'tool_profile')
        INTO new_principals FROM jsonb_each(new_policy->'principals');
    IF old_principals IS DISTINCT FROM new_principals THEN
        RETURN false;
    END IF;

    UPDATE ato_cluster.meta SET policy_sha256 = digest, policy = new_policy WHERE singleton;
    RETURN true;
END;
$$;
REVOKE ALL ON FUNCTION ato_cluster.reload_decision_policy(text, text, text) FROM PUBLIC;
