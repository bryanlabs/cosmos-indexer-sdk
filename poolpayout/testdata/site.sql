-- The tables of the site's accounts database that name wallets, without indexes,
-- triggers and file storage.
CREATE TABLE saved_reports (
  id SERIAL PRIMARY KEY,
  email TEXT NOT NULL,
  name TEXT NOT NULL,
  chain TEXT NOT NULL,
  addresses TEXT[] NOT NULL,
  start_date TIMESTAMPTZ,
  end_date TIMESTAMPTZ,
  entity_name TEXT,
  entity_type TEXT,
  entity_retirement BOOLEAN,
  asset_decisions JSONB NOT NULL DEFAULT '{}'::jsonb,
  user_tags JSONB NOT NULL DEFAULT '{}'::jsonb,
  own_transfers TEXT,
  entity_id INTEGER,
  open_close_id BIGINT,
  UNIQUE (email, name)
);
CREATE TABLE tax_entities (
  id SERIAL PRIMARY KEY,
  email TEXT NOT NULL,
  name TEXT NOT NULL,
  type TEXT NOT NULL,
  addresses TEXT[] NOT NULL DEFAULT '{}',
  account_mapping JSONB,
  UNIQUE (email, name)
);
CREATE TABLE saved_report_closes (
  id BIGSERIAL PRIMARY KEY,
  report_id INTEGER NOT NULL REFERENCES saved_reports(id) ON DELETE CASCADE,
  report_revision BIGINT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('building', 'active')),
  closed_at TIMESTAMPTZ,
  closed_by TEXT NOT NULL,
  period_start TIMESTAMPTZ,
  period_end TIMESTAMPTZ,
  query JSONB NOT NULL,
  reopened_at TIMESTAMPTZ
);
CREATE TABLE tax_report_shares (
  report_id INTEGER PRIMARY KEY REFERENCES saved_reports(id) ON DELETE CASCADE,
  email TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  snapshot JSONB NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL DEFAULT now() + interval '30 days'
);
CREATE TABLE tax_close_schedules (
  id SERIAL PRIMARY KEY,
  user_id TEXT NOT NULL,
  report_id INTEGER NOT NULL REFERENCES saved_reports(id) ON DELETE CASCADE,
  entity_id INTEGER REFERENCES tax_entities(id) ON DELETE CASCADE,
  active BOOLEAN NOT NULL DEFAULT true,
  next_run_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE tax_close_package_runs (
  id SERIAL PRIMARY KEY,
  schedule_id INTEGER REFERENCES tax_close_schedules(id) ON DELETE SET NULL,
  report_id INTEGER REFERENCES saved_reports(id) ON DELETE SET NULL,
  package_report_id INTEGER REFERENCES saved_reports(id) ON DELETE SET NULL,
  package_close_id BIGINT REFERENCES saved_report_closes(id) ON DELETE SET NULL,
  period_start DATE NOT NULL,
  period_end DATE NOT NULL,
  manifest JSONB
);
