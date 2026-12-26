CREATE TABLE repository_generations (
 id INTEGER PRIMARY KEY, token TEXT UNIQUE NOT NULL, repository TEXT NOT NULL,
 name TEXT NOT NULL, flat INTEGER NOT NULL, state TEXT NOT NULL,
 build_token TEXT, migration BLOB, created_at INTEGER NOT NULL DEFAULT (unixepoch()), published_at INTEGER
);
CREATE INDEX generations_by_name ON repository_generations(repository,name,state);
CREATE TABLE packages (
 id INTEGER PRIMARY KEY, generation_id INTEGER NOT NULL REFERENCES repository_generations ON DELETE CASCADE,
 pkgname TEXT NOT NULL, origin TEXT NOT NULL, abi TEXT NOT NULL, flavor TEXT NOT NULL,
 digest TEXT NOT NULL, inputs TEXT NOT NULL, versionless INTEGER NOT NULL, libraries_known INTEGER NOT NULL,
 attributes BLOB NOT NULL, UNIQUE(generation_id,pkgname)
);
CREATE INDEX packages_by_input ON packages(origin,abi,inputs);
CREATE TABLE package_dependencies (
 package_id INTEGER NOT NULL REFERENCES packages ON DELETE CASCADE, kind TEXT NOT NULL,
 ordinal INTEGER NOT NULL, dependency TEXT NOT NULL, PRIMARY KEY(package_id,kind,ordinal)
) WITHOUT ROWID;
CREATE INDEX consumers ON package_dependencies(dependency,package_id);
CREATE TABLE package_options (
 package_id INTEGER NOT NULL REFERENCES packages ON DELETE CASCADE, ordinal INTEGER NOT NULL,
 value TEXT NOT NULL, PRIMARY KEY(package_id,ordinal)
) WITHOUT ROWID;
CREATE TABLE package_libraries (
 package_id INTEGER NOT NULL REFERENCES packages ON DELETE CASCADE, kind TEXT NOT NULL,
 ordinal INTEGER NOT NULL, name TEXT NOT NULL, PRIMARY KEY(package_id,kind,ordinal)
) WITHOUT ROWID;
CREATE TABLE port_metadata (
 context TEXT NOT NULL, origin TEXT NOT NULL, pkgname TEXT NOT NULL,
 inputs TEXT NOT NULL, attributes BLOB NOT NULL, expected_names BLOB,
 PRIMARY KEY(context,origin)
) WITHOUT ROWID;
