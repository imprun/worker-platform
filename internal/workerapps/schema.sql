CREATE TABLE IF NOT EXISTS worker_apps (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    app_id text NOT NULL,
    name text NOT NULL,
    profile text NOT NULL,
    package jsonb NOT NULL,
    PRIMARY KEY (organization_id, project_id, app_id),
    UNIQUE (organization_id, project_id, name)
);

ALTER TABLE worker_apps ADD COLUMN IF NOT EXISTS deletion_request text NOT NULL DEFAULT '';
ALTER TABLE worker_apps ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
ALTER TABLE worker_apps ADD COLUMN IF NOT EXISTS retirement_actor jsonb;
CREATE UNIQUE INDEX IF NOT EXISTS worker_apps_active_name
    ON worker_apps (organization_id, project_id, name) WHERE deleted_at IS NULL;
ALTER TABLE worker_apps DROP CONSTRAINT IF EXISTS worker_apps_organization_id_project_id_name_key;

CREATE TABLE IF NOT EXISTS worker_pool_assignments (
    organization_id text NOT NULL,
    project_id text NOT NULL,
    worker_pool_id text NOT NULL,
    assignment_id text NOT NULL,
    profile text NOT NULL,
    profile_uid text NOT NULL,
    profile_generation bigint NOT NULL,
    PRIMARY KEY (organization_id, project_id, worker_pool_id),
    UNIQUE (organization_id, project_id, assignment_id)
);

CREATE TABLE IF NOT EXISTS worker_app_production_releases (
    release_id text PRIMARY KEY,
    organization_id text NOT NULL,
    project_id text NOT NULL,
    app_id text NOT NULL,
    promotion_id text NOT NULL,
    snapshot jsonb NOT NULL,
    execution_profile jsonb,
    worker_uid text NOT NULL DEFAULT '',
    state text NOT NULL DEFAULT 'preparing' CHECK (state IN ('preparing', 'ready', 'failed', 'uncertain')),
    reason text NOT NULL DEFAULT '',
    execution_revision text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    checked_at timestamptz,
    next_probe_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    lease_id uuid,
    lease_until timestamptz,
    UNIQUE (organization_id, project_id, promotion_id),
    FOREIGN KEY (organization_id, project_id, app_id) REFERENCES worker_apps (organization_id, project_id, app_id),
    CHECK ((lease_id IS NULL) = (lease_until IS NULL))
);

CREATE INDEX IF NOT EXISTS worker_app_production_reconcile ON worker_app_production_releases
    (organization_id, project_id, next_probe_at) WHERE state <> 'failed';
CREATE INDEX IF NOT EXISTS worker_app_production_app_ref ON worker_app_production_releases
    (organization_id, project_id, app_id);
