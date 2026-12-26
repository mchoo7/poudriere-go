-- The legacy tobuild list omits ignored packages and their dependents.
-- Older plans only recorded a count. Leave ambiguous membership unknown
-- until the validated plan is available on resume.
ALTER TABLE jobs ADD COLUMN to_build INTEGER CHECK(to_build IN (0,1));
UPDATE jobs SET to_build=(SELECT CASE WHEN n=0 THEN 0 WHEN n=(SELECT n FROM build_stats q WHERE q.build_id=jobs.build_id AND kind='queued') THEN 1 END
 FROM build_stats WHERE build_id=jobs.build_id AND kind='tobuild');
CREATE INDEX jobs_in_plan_order ON jobs(build_id,plan_order);

-- Older versions stored the log classifier's label in failure_reason.
DROP VIEW port_history;
DROP TRIGGER preserve_statistics;
ALTER TABLE jobs RENAME COLUMN failure_reason TO failure_class;
ALTER TABLE jobs ADD COLUMN failure_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE job_attempts ADD COLUMN failure_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE historical_jobs RENAME COLUMN failure_reason TO failure_class;
ALTER TABLE historical_jobs ADD COLUMN failure_reason TEXT NOT NULL DEFAULT '';
CREATE TRIGGER preserve_statistics BEFORE DELETE ON builds WHEN OLD.deleting=1 AND OLD.dry=0 BEGIN
 INSERT INTO historical_builds VALUES (OLD.token,OLD.name,OLD.architecture,OLD.started_at,OLD.ended_at,OLD.state,
 (SELECT count(*) FROM plan_ports WHERE build_id=OLD.id AND action='reused'),
 (SELECT coalesce(sum(max(0,ended_at-started_at)),0) FROM build_runs WHERE build_id=OLD.id));
 INSERT INTO historical_jobs SELECT OLD.token,p.origin,p.flavor,p.subpackage,j.pkgname,j.result,j.elapsed,j.failure_phase,j.failure_class,j.failure_reason
 FROM jobs j JOIN plan_ports p USING(build_id,producer) WHERE j.build_id=OLD.id;
END;
CREATE VIEW port_history AS
 SELECT b.token,b.name,b.architecture,b.started_at,p.origin,p.flavor,p.subpackage,j.pkgname,j.result,j.elapsed,
 j.failure_phase,j.failure_class,j.failure_reason,1 AS retained FROM builds b JOIN jobs j ON j.build_id=b.id JOIN plan_ports p ON p.build_id=b.id AND p.producer=j.producer
 WHERE b.deleting=0 AND b.dry=0 AND b.ended_at IS NOT NULL
 UNION ALL SELECT b.token,b.name,b.architecture,b.started_at,j.origin,j.flavor,j.subpackage,j.pkgname,j.result,j.elapsed,
 j.failure_phase,j.failure_class,j.failure_reason,0 FROM historical_jobs j JOIN historical_builds b USING(token);
