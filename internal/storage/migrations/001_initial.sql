CREATE TABLE builds (
 id INTEGER PRIMARY KEY, name TEXT UNIQUE NOT NULL, token TEXT UNIQUE NOT NULL,
 jail TEXT NOT NULL, tree TEXT NOT NULL, set_name TEXT NOT NULL,
 overlays TEXT NOT NULL, git_hash TEXT NOT NULL, git_dirty TEXT NOT NULL,
 plan_hash TEXT NOT NULL, started_at INTEGER NOT NULL, ended_at INTEGER,
 state TEXT NOT NULL, status TEXT NOT NULL, dry INTEGER NOT NULL, tracking INTEGER NOT NULL,
 deleting INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX builds_by_time ON builds(started_at DESC,name DESC);
CREATE TABLE build_runs (
 id INTEGER PRIMARY KEY, build_id INTEGER NOT NULL REFERENCES builds ON DELETE CASCADE,
 started_at INTEGER NOT NULL, ended_at INTEGER, state TEXT NOT NULL, reason TEXT, workers INTEGER NOT NULL
);
CREATE INDEX runs_by_build ON build_runs(build_id,id);
CREATE UNIQUE INDEX live_run ON build_runs(build_id) WHERE ended_at IS NULL;
CREATE TABLE build_stats (
 build_id INTEGER NOT NULL REFERENCES builds ON DELETE CASCADE, kind TEXT NOT NULL, n INTEGER NOT NULL,
 PRIMARY KEY(build_id,kind)
) WITHOUT ROWID;
CREATE TABLE jobs (
 id INTEGER PRIMARY KEY, build_id INTEGER NOT NULL REFERENCES builds ON DELETE CASCADE,
 producer TEXT NOT NULL, origin TEXT NOT NULL, flavor TEXT NOT NULL, subpackage TEXT NOT NULL,
 pkgname TEXT NOT NULL, priority INTEGER NOT NULL, inputs TEXT NOT NULL, reason TEXT NOT NULL,
 state TEXT NOT NULL DEFAULT 'pending', result TEXT NOT NULL DEFAULT 'queued', detail TEXT NOT NULL DEFAULT '',
 elapsed INTEGER NOT NULL DEFAULT 0, blocked_by INTEGER REFERENCES jobs ON DELETE SET NULL,
 available INTEGER NOT NULL DEFAULT 0, package_ready INTEGER NOT NULL DEFAULT 0,
 impact INTEGER NOT NULL DEFAULT 0, ordinal INTEGER NOT NULL,
 rank INTEGER GENERATED ALWAYS AS (CASE result WHEN 'failed' THEN 0 WHEN 'built' THEN 1
 WHEN 'ignored' THEN 2 WHEN 'skipped' THEN 3 WHEN 'fetched' THEN 4 WHEN 'inspected' THEN 5 ELSE 6 END),
 search TEXT NOT NULL,
 UNIQUE(build_id,producer), UNIQUE(build_id,pkgname)
);
CREATE INDEX jobs_by_position ON jobs(build_id,rank,ordinal);
CREATE INDEX jobs_by_result ON jobs(build_id,result,ordinal);
CREATE INDEX jobs_by_origin ON jobs(build_id,origin,flavor);
CREATE INDEX jobs_by_impact ON jobs(build_id,impact DESC);
CREATE INDEX jobs_by_blocker ON jobs(blocked_by);
CREATE TABLE job_dependencies (
 job_id INTEGER NOT NULL REFERENCES jobs ON DELETE CASCADE,
 dependency_id INTEGER NOT NULL REFERENCES jobs ON DELETE CASCADE,
 kind TEXT NOT NULL, PRIMARY KEY(job_id,dependency_id,kind)
) WITHOUT ROWID;
CREATE INDEX reverse_deps ON job_dependencies(dependency_id,job_id);
CREATE TABLE job_outputs (
 job_id INTEGER NOT NULL REFERENCES jobs ON DELETE CASCADE,
 pkgname TEXT NOT NULL, digest TEXT, PRIMARY KEY(job_id,pkgname)
) WITHOUT ROWID;
CREATE TABLE job_attempts (
 id INTEGER PRIMARY KEY, job_id INTEGER NOT NULL REFERENCES jobs ON DELETE CASCADE,
 run_id INTEGER NOT NULL REFERENCES build_runs ON DELETE CASCADE, builder INTEGER NOT NULL, start_clock INTEGER NOT NULL,
 state TEXT NOT NULL, started_at INTEGER NOT NULL, ended_at INTEGER, detail TEXT,
 UNIQUE(run_id,job_id)
);
CREATE INDEX attempts_by_job ON job_attempts(job_id);
CREATE UNIQUE INDEX active_builder ON job_attempts(run_id,builder) WHERE ended_at IS NULL;
CREATE TABLE logs (
 attempt_id INTEGER PRIMARY KEY REFERENCES job_attempts ON DELETE CASCADE,
 path TEXT NOT NULL, start_offset INTEGER NOT NULL, end_offset INTEGER
);
CREATE TABLE job_phases (
 id INTEGER PRIMARY KEY, attempt_id INTEGER NOT NULL REFERENCES job_attempts ON DELETE CASCADE,
 phase TEXT NOT NULL, start_clock INTEGER NOT NULL, started_at INTEGER NOT NULL, ended_at INTEGER,
 start_offset INTEGER NOT NULL, end_offset INTEGER
);
CREATE INDEX phases_by_attempt ON job_phases(attempt_id,id);
CREATE TABLE build_events (
 id INTEGER PRIMARY KEY AUTOINCREMENT, build_id INTEGER NOT NULL REFERENCES builds ON DELETE CASCADE,
 job_id INTEGER REFERENCES jobs ON DELETE CASCADE, kind TEXT NOT NULL, at INTEGER NOT NULL
);
CREATE INDEX events_by_build ON build_events(build_id,id);
CREATE INDEX events_by_job ON build_events(job_id);
CREATE TABLE resource_samples (
 id INTEGER PRIMARY KEY, build_id INTEGER NOT NULL REFERENCES builds ON DELETE CASCADE,
 at INTEGER NOT NULL, clock INTEGER NOT NULL, elapsed INTEGER NOT NULL, loadavg TEXT NOT NULL, swap TEXT NOT NULL
);
CREATE INDEX samples_by_build ON resource_samples(build_id,id);
