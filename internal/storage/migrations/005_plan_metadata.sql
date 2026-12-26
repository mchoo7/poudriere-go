-- The query cache is disposable. The resolution and the identities of
-- reusable archives belong to the logical build until log cleanup.
ALTER TABLE builds ADD COLUMN package_abi TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN metadata_saved INTEGER NOT NULL DEFAULT 0;
CREATE TABLE plan_options (
 build_id INTEGER NOT NULL, producer TEXT NOT NULL, ordinal INTEGER NOT NULL, value TEXT NOT NULL,
 FOREIGN KEY(build_id,producer) REFERENCES plan_ports ON DELETE CASCADE,
 PRIMARY KEY(build_id,producer,ordinal)
) WITHOUT ROWID;
CREATE TABLE plan_distfiles (
 build_id INTEGER NOT NULL, producer TEXT NOT NULL, ordinal INTEGER NOT NULL, path TEXT NOT NULL,
 FOREIGN KEY(build_id,producer) REFERENCES plan_ports ON DELETE CASCADE,
 PRIMARY KEY(build_id,producer,ordinal)
) WITHOUT ROWID;
CREATE TABLE plan_archives (
 build_id INTEGER NOT NULL, producer TEXT NOT NULL, pkgname TEXT NOT NULL,
 version TEXT NOT NULL, reused_artifact INTEGER REFERENCES artifacts,
 FOREIGN KEY(build_id,producer) REFERENCES plan_ports ON DELETE CASCADE,
 PRIMARY KEY(build_id,producer,pkgname)
) WITHOUT ROWID;
CREATE INDEX plan_archive_artifact ON plan_archives(reused_artifact);
CREATE INDEX generations_by_build ON repository_generations(build_token,state);
INSERT INTO plan_archives
 SELECT j.build_id,j.producer,o.pkgname,pkgversion(o.pkgname),NULL
 FROM jobs j JOIN job_outputs o ON j.id=o.job_id;
INSERT OR IGNORE INTO plan_archives
 SELECT build_id,producer,pkgname,pkgversion(pkgname),NULL FROM plan_ports;
CREATE VIEW resolved_archives AS
 SELECT p.build_id,p.producer,p.pkgname,p.version,b.package_abi AS abi,
 coalesce(o.artifact_id,p.reused_artifact) AS artifact_id
 FROM plan_archives p JOIN builds b ON b.id=p.build_id
 LEFT JOIN jobs j ON j.build_id=p.build_id AND j.producer=p.producer
 LEFT JOIN job_outputs o ON o.job_id=j.id AND o.pkgname=p.pkgname;
