-- 0001_init.sql: initial PostgreSQL schema for the print system.

CREATE TABLE IF NOT EXISTS users (
    telegram_id BIGINT PRIMARY KEY,
    username TEXT NULL,
    first_name TEXT NULL,
    last_name TEXT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending','approved','blocked')),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    last_seen_at TIMESTAMPTZ NULL
);
CREATE INDEX IF NOT EXISTS idx_users_status_created ON users (status, created_at);
CREATE INDEX IF NOT EXISTS idx_users_username ON users (username);

CREATE TABLE IF NOT EXISTS system_settings (
    key TEXT PRIMARY KEY,
    value JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    updated_by_admin_id BIGINT NULL
);

CREATE TABLE IF NOT EXISTS print_nodes (
    id UUID PRIMARY KEY,
    display_name TEXT NOT NULL,
    platform TEXT NOT NULL CHECK (platform IN ('windows','linux')),
    os_release TEXT NULL,
    agent_version TEXT NULL,
    credential_hash TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('online','offline','revoked','unknown')),
    last_seen_at TIMESTAMPTZ NULL,
    lease_until TIMESTAMPTZ NULL,
    last_sync_cursor BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NULL
);

CREATE TABLE IF NOT EXISTS printers (
    id UUID PRIMARY KEY,
    pc_id UUID NOT NULL REFERENCES print_nodes(id) ON DELETE CASCADE,
    os_printer_key TEXT NOT NULL,
    system_name TEXT NOT NULL,
    display_name TEXT NOT NULL,
    published BOOLEAN NOT NULL DEFAULT FALSE,
    installed BOOLEAN NOT NULL DEFAULT TRUE,
    os_state TEXT NULL,
    capabilities_schema_version INTEGER NOT NULL,
    capabilities_hash TEXT NOT NULL,
    capabilities JSONB NOT NULL,
    last_seen_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    UNIQUE (pc_id, os_printer_key)
);
CREATE INDEX IF NOT EXISTS idx_printers_published ON printers (published, installed, pc_id);

CREATE TABLE IF NOT EXISTS print_jobs (
    id UUID PRIMARY KEY,
    user_telegram_id BIGINT NOT NULL REFERENCES users(telegram_id),
    pc_id UUID NULL REFERENCES print_nodes(id),
    printer_id UUID NULL REFERENCES printers(id),
    source_filename TEXT NOT NULL,
    source_mime TEXT NOT NULL,
    source_size BIGINT NOT NULL,
    source_sha256 TEXT NOT NULL,
    source_storage_key TEXT NULL,
    pdf_sha256 TEXT NOT NULL,
    pdf_storage_key TEXT NULL,
    page_count INTEGER NOT NULL,
    settings JSONB NOT NULL,
    settings_schema_version INTEGER NOT NULL DEFAULT 1,
    capabilities_hash TEXT NOT NULL DEFAULT '',
    revision BIGINT NOT NULL DEFAULT 1,
    status TEXT NOT NULL CHECK (status IN ('awaiting_configuration','queued','received','printing','failed','completed','cancelled','deleted_on_pc','expired')),
    settings_owner TEXT NOT NULL DEFAULT 'telegram' CHECK (settings_owner IN ('telegram','pc')),
    pc_received_at TIMESTAMPTZ NULL,
    pc_claimed_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    expiry_warning_sent_at TIMESTAMPTZ NULL,
    completed_at TIMESTAMPTZ NULL,
    deleted_at TIMESTAMPTZ NULL,
    sync_conflict BOOLEAN NOT NULL DEFAULT FALSE,
    telegram_chat_id BIGINT NULL,
    telegram_message_id BIGINT NULL,
    confirm_idempotency_key TEXT NULL,
    received_idempotency_key TEXT NULL,
    claim_idempotency_key TEXT NULL,
    claim_result JSONB NULL
);
CREATE INDEX IF NOT EXISTS idx_jobs_pc_status_created ON print_jobs (pc_id, status, created_at);
CREATE INDEX IF NOT EXISTS idx_jobs_user_created ON print_jobs (user_telegram_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_status_expires ON print_jobs (status, expires_at);
CREATE INDEX IF NOT EXISTS idx_jobs_owner_status ON print_jobs (settings_owner, status);

CREATE TABLE IF NOT EXISTS print_attempts (
    id UUID PRIMARY KEY,
    job_id UUID NOT NULL REFERENCES print_jobs(id) ON DELETE CASCADE,
    attempt_no INTEGER NOT NULL,
    pc_id UUID NOT NULL REFERENCES print_nodes(id),
    printer_id UUID NOT NULL REFERENCES printers(id),
    settings_snapshot JSONB NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('starting','submitted','processing','completed','failed','cancelled','unknown')),
    os_job_id TEXT NULL,
    idempotency_key TEXT UNIQUE NULL,
    started_at TIMESTAMPTZ NOT NULL,
    submitted_at TIMESTAMPTZ NULL,
    finished_at TIMESTAMPTZ NULL,
    error_code TEXT NULL,
    error_message TEXT NULL,
    raw_status JSONB NULL,
    UNIQUE (job_id, attempt_no)
);
CREATE INDEX IF NOT EXISTS idx_attempts_job ON print_attempts (job_id, attempt_no);

CREATE TABLE IF NOT EXISTS print_job_events (
    id BIGSERIAL PRIMARY KEY,
    job_id UUID NOT NULL REFERENCES print_jobs(id) ON DELETE CASCADE,
    event_type TEXT NOT NULL,
    actor_type TEXT NOT NULL CHECK (actor_type IN ('user','admin','pc','system')),
    actor_id TEXT NULL,
    from_status TEXT NULL,
    to_status TEXT NULL,
    revision BIGINT NOT NULL DEFAULT 0,
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_job_events_job ON print_job_events (job_id, id);

CREATE TABLE IF NOT EXISTS device_enrollment_tokens (
    id UUID PRIMARY KEY,
    token_hash TEXT NOT NULL UNIQUE,
    created_by_admin_id BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ NULL,
    used_by_pc_id UUID NULL
);

CREATE TABLE IF NOT EXISTS telegram_outbox (
    id UUID PRIMARY KEY,
    idempotency_key TEXT NOT NULL UNIQUE,
    chat_id BIGINT NOT NULL,
    payload JSONB NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending','sent','failed')) DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    last_error TEXT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    sent_at TIMESTAMPTZ NULL
);
CREATE INDEX IF NOT EXISTS idx_tg_outbox_due ON telegram_outbox (status, next_attempt_at);

CREATE TABLE IF NOT EXISTS user_printer_preferences (
    user_telegram_id BIGINT NOT NULL REFERENCES users(telegram_id) ON DELETE CASCADE,
    printer_id UUID NOT NULL REFERENCES printers(id) ON DELETE CASCADE,
    capabilities_hash TEXT NOT NULL,
    settings JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (user_telegram_id, printer_id)
);

CREATE TABLE IF NOT EXISTS device_outbox_events (
    id BIGSERIAL PRIMARY KEY,
    pc_id UUID NOT NULL REFERENCES print_nodes(id) ON DELETE CASCADE,
    event_type TEXT NOT NULL,
    job_id UUID NULL,
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL,
    acked_at TIMESTAMPTZ NULL
);
CREATE INDEX IF NOT EXISTS idx_device_outbox_pc_id ON device_outbox_events (pc_id, id);

CREATE TABLE IF NOT EXISTS processed_telegram_updates (
    update_id BIGINT PRIMARY KEY,
    processed_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS telegram_media_groups (
    media_group_id TEXT PRIMARY KEY,
    user_telegram_id BIGINT NOT NULL,
    chat_id BIGINT NOT NULL,
    items JSONB NOT NULL DEFAULT '[]'::jsonb,
    last_update_at TIMESTAMPTZ NOT NULL,
    finalized_at TIMESTAMPTZ NULL
);

CREATE TABLE IF NOT EXISTS file_cleanup (
    id BIGSERIAL PRIMARY KEY,
    storage_key TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    deleted_at TIMESTAMPTZ NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NULL
);
CREATE INDEX IF NOT EXISTS idx_file_cleanup_pending ON file_cleanup (deleted_at) WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS device_inbound_events (
    pc_id UUID NOT NULL REFERENCES print_nodes(id) ON DELETE CASCADE,
    event_id TEXT NOT NULL,
    result JSONB NOT NULL DEFAULT '{}'::jsonb,
    received_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (pc_id, event_id)
);
