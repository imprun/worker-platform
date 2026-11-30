CREATE OR REPLACE FUNCTION worker_apps_guard_retirement() RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $guard$
DECLARE
    retained boolean;
BEGIN
    IF (NEW.deletion_request <> '' AND NEW.deletion_request IS DISTINCT FROM OLD.deletion_request)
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
    RETURN NEW;
END;
$guard$;

REVOKE ALL ON FUNCTION worker_apps_guard_retirement() FROM PUBLIC;

CREATE OR REPLACE TRIGGER worker_apps_retirement_guard
    BEFORE UPDATE ON worker_apps
    FOR EACH ROW EXECUTE FUNCTION worker_apps_guard_retirement();

ALTER TABLE worker_apps ENABLE ALWAYS TRIGGER worker_apps_retirement_guard;
