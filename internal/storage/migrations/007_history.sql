-- A per-master cursor also accounts for build deletion and events on
-- builds other than "latest". Retiring old events must not rewind it.
CREATE TABLE history_state (
 id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL, directory TEXT NOT NULL
);
INSERT INTO history_state VALUES(1,0,'');
CREATE TRIGGER history_event AFTER INSERT ON build_events BEGIN
 UPDATE history_state SET revision=revision+1;
END;
CREATE TRIGGER history_add AFTER INSERT ON builds BEGIN
 UPDATE history_state SET revision=revision+1,directory='';
END;
CREATE TRIGGER history_remove AFTER DELETE ON builds BEGIN
 UPDATE history_state SET revision=revision+1,directory='';
END;
CREATE TRIGGER history_visibility AFTER UPDATE OF deleting ON builds WHEN NEW.deleting<>OLD.deleting BEGIN
 UPDATE history_state SET revision=revision+1,directory='';
END;
