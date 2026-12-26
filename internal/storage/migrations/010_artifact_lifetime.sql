-- Content identities can outlive a generation, a producer or a reused
-- plan. Release them only when the last of all three references is gone.
CREATE VIEW unused_artifacts AS
 SELECT a.id FROM artifacts a
 WHERE NOT EXISTS (SELECT 1 FROM packages WHERE artifact_id=a.id)
 AND NOT EXISTS (SELECT 1 FROM job_outputs WHERE artifact_id=a.id)
 AND NOT EXISTS (SELECT 1 FROM plan_archives WHERE reused_artifact=a.id);

DELETE FROM artifacts WHERE id IN (SELECT id FROM unused_artifacts);

CREATE TRIGGER release_package_artifact AFTER DELETE ON packages
 WHEN OLD.artifact_id IS NOT NULL BEGIN
 DELETE FROM artifacts WHERE id IN (SELECT id FROM unused_artifacts WHERE id=OLD.artifact_id);
END;
CREATE TRIGGER release_output_artifact AFTER DELETE ON job_outputs
 WHEN OLD.artifact_id IS NOT NULL BEGIN
 DELETE FROM artifacts WHERE id IN (SELECT id FROM unused_artifacts WHERE id=OLD.artifact_id);
END;
CREATE TRIGGER release_plan_artifact AFTER DELETE ON plan_archives
 WHEN OLD.reused_artifact IS NOT NULL BEGIN
 DELETE FROM artifacts WHERE id IN (SELECT id FROM unused_artifacts WHERE id=OLD.reused_artifact);
END;
