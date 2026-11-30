CREATE OR REPLACE FUNCTION worker_apps_guard_retirement() RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $guard$
DECLARE
    retained boolean;
    actor_changed boolean := NEW.retirement_actor IS DISTINCT FROM OLD.retirement_actor;
BEGIN
    IF actor_changed
        OR (NEW.deletion_request <> '' AND NEW.deletion_request IS DISTINCT FROM OLD.deletion_request)
        OR (NEW.deleted_at IS NOT NULL AND NEW.deleted_at IS DISTINCT FROM OLD.deleted_at) THEN
        -- A concurrent release can commit while this statement waits for the app row.
        -- Run the lookup with a fresh snapshot after acquiring that row lock.
        IF current_setting('transaction_isolation') <> 'read committed' THEN
            RAISE EXCEPTION 'worker app retirement requires read committed isolation';
        END IF;

        EXECUTE format(
            'SELECT EXISTS (SELECT 1 FROM %I.worker_app_production_releases
             WHERE organization_id = $1 AND project_id = $2 AND app_id = $3)',
            TG_TABLE_SCHEMA
        ) INTO retained USING OLD.organization_id, OLD.project_id, OLD.app_id;
        IF retained THEN
            RAISE EXCEPTION 'worker app has a retained production release'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'worker_apps_retained_release';
        END IF;
    END IF;

    IF actor_changed THEN
        IF OLD.deletion_request = '' OR NEW.deletion_request IS DISTINCT FROM OLD.deletion_request
            OR OLD.deleted_at IS NOT NULL OR NEW.deleted_at IS NOT NULL
            OR jsonb_typeof(NEW.retirement_actor) IS DISTINCT FROM 'object'
            OR EXISTS (
                SELECT 1
                FROM unnest(ARRAY['atespace', 'name', 'uid', 'workerUid', 'workerNamespace']) AS field(key)
                WHERE jsonb_typeof(NEW.retirement_actor -> field.key) IS DISTINCT FROM 'string'
                    OR btrim(NEW.retirement_actor ->> field.key) = ''
            )
            OR NEW.retirement_actor ->> 'name' !~ '^wp-app-[a-f0-9]{36}-[a-f0-9]{18}$'
            OR NEW.retirement_actor ->> 'uid' !~ '^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$' THEN
            RAISE EXCEPTION 'worker app Actor proof requires an active retirement reservation and a valid identity'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'worker_apps_retirement_actor';
        END IF;
        IF OLD.retirement_actor IS NOT NULL AND (
            NEW.retirement_actor ->> 'workerUid' IS DISTINCT FROM OLD.retirement_actor ->> 'workerUid'
            OR NEW.retirement_actor ->> 'workerNamespace' IS DISTINCT FROM OLD.retirement_actor ->> 'workerNamespace'
            OR NEW.retirement_actor ->> 'atespace' IS DISTINCT FROM OLD.retirement_actor ->> 'atespace'
            OR left(NEW.retirement_actor ->> 'name', -18) IS DISTINCT FROM left(OLD.retirement_actor ->> 'name', -18)
            OR (NEW.retirement_actor ->> 'name' = OLD.retirement_actor ->> 'name'
                AND NEW.retirement_actor ->> 'uid' IS DISTINCT FROM OLD.retirement_actor ->> 'uid')
        ) THEN
            RAISE EXCEPTION 'worker app Actor proof must stay bound to the same development Worker'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'worker_apps_retirement_actor';
        END IF;
    END IF;

    IF OLD.retirement_actor IS NOT NULL
        AND (NEW.deletion_request IS DISTINCT FROM OLD.deletion_request OR NEW.deleted_at IS DISTINCT FROM OLD.deleted_at)
        AND (OLD.deleted_at IS NOT NULL OR OLD.deletion_request = '' OR NEW.deleted_at IS NULL OR NEW.deletion_request <> '') THEN
        RAISE EXCEPTION 'worker app Actor proof requires preserving its reservation until retirement completes'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'worker_apps_retirement_actor';
    END IF;
    RETURN NEW;
END;
$guard$;

REVOKE ALL ON FUNCTION worker_apps_guard_retirement() FROM PUBLIC;

CREATE OR REPLACE TRIGGER worker_apps_retirement_guard
    BEFORE UPDATE ON worker_apps
    FOR EACH ROW EXECUTE FUNCTION worker_apps_guard_retirement();

ALTER TABLE worker_apps ENABLE ALWAYS TRIGGER worker_apps_retirement_guard;
