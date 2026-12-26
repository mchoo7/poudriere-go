package storage

import (
	"database/sql"
	"errors"
)

// Package holds the verified archive's build inputs and manifest data.
// Attributes carries ports-specific fields needed when reopening a repository.
type Package struct {
	Origin, ABI, Flavor, Inputs                 string
	Versionless, LibrariesKnown                 bool
	Attributes                                  []byte
	Build, Runtime, Options, Requires, Provides []string
}

// PackageWriter is scoped to one job completion or inventory transaction.
type PackageWriter struct {
	pkg, dep, opt, lib, abi *sql.Stmt
}

func PreparePackages(tx *sql.Tx) (*PackageWriter, error) {
	var w PackageWriter
	var err error
	w.pkg, err = tx.Prepare("INSERT INTO packages(pkgname,origin,abi,flavor,digest,inputs,versionless,libraries_known,attributes,artifact_id) VALUES(?,?,?,?,?,?,?,?,?,?)")
	if err != nil {
		return nil, err
	}
	w.dep, err = tx.Prepare("INSERT INTO package_dependencies VALUES(?,?,?,?)")
	if err != nil {
		return nil, err
	}
	w.opt, err = tx.Prepare("INSERT INTO package_options VALUES(?,?,?)")
	if err != nil {
		return nil, err
	}
	w.lib, err = tx.Prepare("INSERT INTO package_libraries VALUES(?,?,?,?)")
	if err != nil {
		return nil, err
	}
	w.abi, err = tx.Prepare("UPDATE artifacts SET abi=? WHERE id=? AND abi IS NULL")
	if err != nil {
		return nil, err
	}
	// database/sql closes transaction-local statements on commit or rollback.
	return &w, nil
}

func (w *PackageWriter) Add(name, digest string, artifact sql.NullInt64, p Package) (int64, error) {
	if artifact.Valid != (digest != "") {
		return 0, errors.New("inconsistent package content identity")
	}
	if artifact.Valid && p.LibrariesKnown && p.ABI != "" {
		if _, err := w.abi.Exec(p.ABI, artifact); err != nil {
			return 0, err
		}
	}
	res, err := w.pkg.Exec(name, p.Origin, p.ABI, p.Flavor, digest, p.Inputs, p.Versionless, p.LibrariesKnown, p.Attributes, artifact)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for i, opt := range p.Options {
		if _, err = w.opt.Exec(id, i, opt); err != nil {
			return 0, err
		}
	}
	for _, list := range []struct {
		stmt   *sql.Stmt
		kind   string
		values []string
	}{{w.dep, "build", p.Build}, {w.dep, "run", p.Runtime}, {w.lib, "requires", p.Requires}, {w.lib, "provides", p.Provides}} {
		for i, value := range list.values {
			if _, err = list.stmt.Exec(id, list.kind, i, value); err != nil {
				return 0, err
			}
		}
	}
	return id, nil
}
