-- A verified job owns a package before publication. Generations can go
-- away while the producing job is still visible (and vice versa).
DROP VIEW generation_packages;
ALTER TABLE packages RENAME TO old_packages;
CREATE TABLE packages (
 id INTEGER PRIMARY KEY, pkgname TEXT NOT NULL, origin TEXT NOT NULL, abi TEXT NOT NULL,
 flavor TEXT NOT NULL, digest TEXT NOT NULL, inputs TEXT NOT NULL, versionless INTEGER NOT NULL,
 libraries_known INTEGER NOT NULL, attributes BLOB NOT NULL, artifact_id INTEGER REFERENCES artifacts
);
INSERT INTO packages SELECT id,pkgname,origin,abi,flavor,digest,inputs,versionless,libraries_known,attributes,artifact_id FROM old_packages;
CREATE TABLE generation_packages (
 generation_id INTEGER NOT NULL REFERENCES repository_generations ON DELETE CASCADE,
 pkgname TEXT NOT NULL, package_id INTEGER NOT NULL REFERENCES packages,
 PRIMARY KEY(generation_id,pkgname)
) WITHOUT ROWID;
CREATE INDEX generations_by_package ON generation_packages(package_id);
INSERT INTO generation_packages SELECT generation_id,pkgname,id FROM old_packages;

-- Move child FKs before dropping the old generation-owned rows.
ALTER TABLE package_dependencies RENAME TO old_dependencies;
ALTER TABLE package_options RENAME TO old_options;
ALTER TABLE package_libraries RENAME TO old_libraries;
CREATE TABLE package_dependencies (
 package_id INTEGER NOT NULL REFERENCES packages ON DELETE CASCADE, kind TEXT NOT NULL,
 ordinal INTEGER NOT NULL, dependency TEXT NOT NULL, PRIMARY KEY(package_id,kind,ordinal)
) WITHOUT ROWID;
CREATE TABLE package_options (
 package_id INTEGER NOT NULL REFERENCES packages ON DELETE CASCADE, ordinal INTEGER NOT NULL,
 value TEXT NOT NULL, PRIMARY KEY(package_id,ordinal)
) WITHOUT ROWID;
CREATE TABLE package_libraries (
 package_id INTEGER NOT NULL REFERENCES packages ON DELETE CASCADE, kind TEXT NOT NULL,
 ordinal INTEGER NOT NULL, name TEXT NOT NULL, PRIMARY KEY(package_id,kind,ordinal)
) WITHOUT ROWID;
INSERT INTO package_dependencies SELECT * FROM old_dependencies;
INSERT INTO package_options SELECT * FROM old_options;
INSERT INTO package_libraries SELECT * FROM old_libraries;
DROP TABLE old_dependencies;
DROP TABLE old_options;
DROP TABLE old_libraries;
DROP TABLE old_packages;
CREATE INDEX consumers ON package_dependencies(dependency,package_id);
CREATE INDEX packages_by_input ON packages(origin,abi,inputs);
CREATE INDEX package_artifact ON packages(artifact_id);

ALTER TABLE job_outputs ADD COLUMN package_id INTEGER REFERENCES packages;
CREATE INDEX output_package ON job_outputs(package_id);
UPDATE job_outputs AS o SET package_id=(
 SELECT p.id FROM jobs j JOIN builds b ON j.build_id=b.id
 JOIN repository_generations g ON g.build_token=b.token AND g.state='published'
 JOIN generation_packages gp ON gp.generation_id=g.id AND gp.pkgname=o.pkgname
 JOIN packages p ON p.id=gp.package_id AND p.artifact_id=o.artifact_id
 WHERE j.id=o.job_id ORDER BY g.id DESC LIMIT 1
) WHERE o.artifact_id IS NOT NULL;

CREATE TRIGGER release_generation_package AFTER DELETE ON generation_packages BEGIN
 DELETE FROM packages WHERE id=OLD.package_id
 AND NOT EXISTS (SELECT 1 FROM generation_packages WHERE package_id=OLD.package_id)
 AND NOT EXISTS (SELECT 1 FROM job_outputs WHERE package_id=OLD.package_id);
END;
CREATE TRIGGER release_job_package AFTER DELETE ON job_outputs WHEN OLD.package_id IS NOT NULL BEGIN
 DELETE FROM packages WHERE id=OLD.package_id
 AND NOT EXISTS (SELECT 1 FROM generation_packages WHERE package_id=OLD.package_id)
 AND NOT EXISTS (SELECT 1 FROM job_outputs WHERE package_id=OLD.package_id);
END;

-- A package can be architecture independent even in an amd64 jail.
-- Keep its manifest ABI with the bytes when old generations expire.
ALTER TABLE artifacts ADD COLUMN abi TEXT;
UPDATE artifacts AS a SET abi=(SELECT nullif(p.abi,'') FROM packages p
 WHERE p.artifact_id=a.id AND p.libraries_known=1 AND p.abi<>'' LIMIT 1);
DROP VIEW resolved_archives;
CREATE VIEW resolved_archives AS
 SELECT p.build_id,p.producer,p.pkgname,p.version,coalesce(a.abi,b.package_abi) AS abi,
 coalesce(o.artifact_id,p.reused_artifact) AS artifact_id
 FROM plan_archives p JOIN builds b ON b.id=p.build_id
 LEFT JOIN jobs j ON j.build_id=p.build_id AND j.producer=p.producer
 LEFT JOIN job_outputs o ON o.job_id=j.id AND o.pkgname=p.pkgname
 LEFT JOIN artifacts a ON a.id=coalesce(o.artifact_id,p.reused_artifact);
