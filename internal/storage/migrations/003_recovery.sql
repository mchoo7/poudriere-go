ALTER TABLE builds ADD COLUMN environment TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN architecture TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN jail_version TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN jail_method TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN tree_method TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN jail_path TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN ports_path TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN all_ports INTEGER NOT NULL DEFAULT 0;
ALTER TABLE build_runs ADD COLUMN run_number INTEGER NOT NULL DEFAULT 1;
UPDATE build_runs AS r SET run_number=(SELECT count(*) FROM build_runs WHERE build_id=r.build_id AND id<=r.id);
CREATE UNIQUE INDEX run_numbers ON build_runs(build_id,run_number);
ALTER TABLE resource_samples ADD COLUMN memory_bytes INTEGER;
ALTER TABLE jobs ADD COLUMN failure_phase TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN failure_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN plan_order INTEGER NOT NULL DEFAULT 0;
UPDATE jobs SET plan_order=ordinal, failure_phase=CASE WHEN result='failed' THEN substr(detail,1,instr(detail||' ',' ')-1) ELSE '' END,
 failure_reason=CASE WHEN result='failed' THEN trim(substr(detail,instr(detail||' ',' ')+1)) ELSE '' END;
CREATE INDEX jobs_by_state ON jobs(build_id,state,id);
CREATE INDEX jobs_by_elapsed ON jobs(build_id,elapsed);
CREATE INDEX jobs_by_port ON jobs(origin,flavor,build_id);
CREATE TABLE requested_origins (
 build_id INTEGER NOT NULL REFERENCES builds ON DELETE CASCADE, ordinal INTEGER NOT NULL, origin TEXT NOT NULL,
 PRIMARY KEY(build_id,ordinal)
) WITHOUT ROWID;
-- Preserve the complete resolution independently of the reduced execution graph.
CREATE TABLE plan_ports (
 build_id INTEGER NOT NULL REFERENCES builds ON DELETE CASCADE, producer TEXT NOT NULL,
 origin TEXT NOT NULL, flavor TEXT NOT NULL, subpackage TEXT NOT NULL, pkgname TEXT NOT NULL,
 inputs TEXT NOT NULL, action TEXT NOT NULL, reason TEXT NOT NULL,
 PRIMARY KEY(build_id,producer)
) WITHOUT ROWID;
CREATE INDEX ports_by_action ON plan_ports(build_id,action);
CREATE TABLE plan_edges (
 build_id INTEGER NOT NULL, producer TEXT NOT NULL, dependency TEXT NOT NULL, kind TEXT NOT NULL,
 FOREIGN KEY(build_id,producer) REFERENCES plan_ports ON DELETE CASCADE,
 PRIMARY KEY(build_id,producer,dependency,kind)
) WITHOUT ROWID;
CREATE INDEX plan_reverse ON plan_edges(build_id,dependency);
INSERT INTO plan_ports SELECT build_id,producer,origin,flavor,subpackage,pkgname,inputs,'scheduled',reason FROM jobs;
UPDATE plan_ports SET origin=substr(origin,1,instr(origin||'~','~')-1), flavor=substr(flavor,1,instr(flavor||'~','~')-1)
 WHERE subpackage<>'';
INSERT INTO plan_edges SELECT j.build_id,j.producer,d.producer,e.kind FROM job_dependencies e JOIN jobs j ON e.job_id=j.id JOIN jobs d ON d.id=e.dependency_id;

-- A content identity survives expiry of a particular repository generation.
CREATE TABLE artifacts (
 id INTEGER PRIMARY KEY, pkgname TEXT NOT NULL, digest TEXT NOT NULL,
 version TEXT NOT NULL, size INTEGER, UNIQUE(pkgname,digest)
);
ALTER TABLE packages ADD COLUMN artifact_id INTEGER REFERENCES artifacts;
ALTER TABLE job_outputs ADD COLUMN artifact_id INTEGER REFERENCES artifacts;
ALTER TABLE job_outputs ADD COLUMN available INTEGER NOT NULL DEFAULT 0;
INSERT OR IGNORE INTO artifacts(pkgname,digest,version) SELECT pkgname,digest,pkgversion(pkgname) FROM packages WHERE digest<>'';
INSERT OR IGNORE INTO artifacts(pkgname,digest,version) SELECT pkgname,digest,pkgversion(pkgname) FROM job_outputs WHERE digest IS NOT NULL;
UPDATE packages SET artifact_id=(SELECT id FROM artifacts a WHERE a.pkgname=packages.pkgname AND a.digest=packages.digest);
UPDATE job_outputs SET available=1, artifact_id=(SELECT id FROM artifacts a WHERE a.pkgname=job_outputs.pkgname AND a.digest=job_outputs.digest) WHERE digest IS NOT NULL;
CREATE INDEX output_artifact ON job_outputs(artifact_id);
CREATE INDEX package_artifact ON packages(artifact_id);
CREATE VIEW generation_packages AS SELECT generation_id,artifact_id,id AS package_id FROM packages;
CREATE TABLE publication_intents (
 attempt_id INTEGER NOT NULL REFERENCES job_attempts ON DELETE CASCADE,
 pkgname TEXT NOT NULL, state TEXT NOT NULL, digest TEXT, size INTEGER,
 PRIMARY KEY(attempt_id,pkgname)
) WITHOUT ROWID;
CREATE TABLE port_metadata_items (
 context TEXT NOT NULL, origin TEXT NOT NULL, kind TEXT NOT NULL, ordinal INTEGER NOT NULL,
 name TEXT NOT NULL, value TEXT NOT NULL,
 PRIMARY KEY(context,origin,kind,ordinal),
 FOREIGN KEY(context,origin) REFERENCES port_metadata ON DELETE CASCADE
) WITHOUT ROWID;
-- The query cache is disposable. Old entries lack the normalized lists.
DELETE FROM port_metadata;
ALTER TABLE port_metadata ADD COLUMN version TEXT NOT NULL DEFAULT '';
ALTER TABLE port_metadata ADD COLUMN flavor TEXT NOT NULL DEFAULT '';
ALTER TABLE port_metadata ADD COLUMN updated_at INTEGER;
ALTER TABLE port_metadata ADD COLUMN architecture TEXT NOT NULL DEFAULT '';
ALTER TABLE port_metadata ADD COLUMN osversion TEXT NOT NULL DEFAULT '';
ALTER TABLE port_metadata ADD COLUMN revision TEXT NOT NULL DEFAULT '';
ALTER TABLE port_metadata ADD COLUMN options_hash TEXT NOT NULL DEFAULT '';

-- History for analysis is independent of live log URLs and build name reuse.
CREATE TABLE historical_builds (
 token TEXT PRIMARY KEY, name TEXT NOT NULL, architecture TEXT NOT NULL, started_at INTEGER NOT NULL,
 ended_at INTEGER, state TEXT NOT NULL, reused INTEGER NOT NULL, execution_seconds INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TABLE historical_jobs (
 token TEXT NOT NULL REFERENCES historical_builds ON DELETE CASCADE, origin TEXT NOT NULL, flavor TEXT NOT NULL,
 subpackage TEXT NOT NULL, pkgname TEXT NOT NULL, result TEXT NOT NULL, elapsed INTEGER NOT NULL,
 failure_phase TEXT NOT NULL, failure_reason TEXT NOT NULL,
 PRIMARY KEY(token,pkgname)
) WITHOUT ROWID;
CREATE INDEX historical_by_port ON historical_jobs(origin,flavor,subpackage);
CREATE TRIGGER preserve_statistics BEFORE DELETE ON builds WHEN OLD.deleting=1 AND OLD.dry=0 BEGIN
 INSERT INTO historical_builds VALUES (OLD.token,OLD.name,OLD.architecture,OLD.started_at,OLD.ended_at,OLD.state,
 (SELECT count(*) FROM plan_ports WHERE build_id=OLD.id AND action='reused'),
 (SELECT coalesce(sum(max(0,ended_at-started_at)),0) FROM build_runs WHERE build_id=OLD.id));
 INSERT INTO historical_jobs SELECT OLD.token,p.origin,p.flavor,p.subpackage,j.pkgname,j.result,j.elapsed,j.failure_phase,j.failure_reason
 FROM jobs j JOIN plan_ports p USING(build_id,producer) WHERE j.build_id=OLD.id;
END;
CREATE VIEW port_history AS
 SELECT b.token,b.name,b.architecture,b.started_at,p.origin,p.flavor,p.subpackage,j.pkgname,j.result,j.elapsed,
 j.failure_phase,j.failure_reason,1 AS retained FROM builds b JOIN jobs j ON j.build_id=b.id JOIN plan_ports p ON p.build_id=b.id AND p.producer=j.producer
 WHERE b.deleting=0 AND b.dry=0 AND b.ended_at IS NOT NULL
 UNION ALL SELECT b.token,b.name,b.architecture,b.started_at,j.origin,j.flavor,j.subpackage,j.pkgname,j.result,j.elapsed,
 j.failure_phase,j.failure_reason,0 FROM historical_jobs j JOIN historical_builds b USING(token);
ALTER TABLE port_metadata DROP COLUMN attributes;
ALTER TABLE port_metadata DROP COLUMN expected_names;
ALTER TABLE port_metadata ADD COLUMN default_flavor TEXT NOT NULL DEFAULT '';
ALTER TABLE port_metadata ADD COLUMN prefix TEXT NOT NULL DEFAULT '';
ALTER TABLE port_metadata ADD COLUMN ignore_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE port_metadata ADD COLUMN need_root INTEGER NOT NULL DEFAULT 0;
ALTER TABLE port_metadata ADD COLUMN restricted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN queue_order INTEGER NOT NULL DEFAULT 0;
UPDATE jobs SET queue_order=ordinal;
CREATE INDEX jobs_by_queue ON jobs(build_id,queue_order);
ALTER TABLE builds ADD COLUMN export_pending INTEGER NOT NULL DEFAULT 0;
-- A crash during repository preparation can precede the staged inventory.
CREATE TABLE repository_preparations (
 repository TEXT NOT NULL, name TEXT NOT NULL, token TEXT NOT NULL, identity TEXT NOT NULL,
 PRIMARY KEY(repository,name)
) WITHOUT ROWID;
