package storage

import "database/sql"

// Schema versions through 3 retained the original queued count but did
// not identify each member of the smaller pre-build inventory.
func (r *Run) upgradeInventory(tx *sql.Tx, jobs []Job) error {
	var missing bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM jobs WHERE build_id=? AND to_build IS NULL)", r.BuildID).Scan(&missing); err != nil || !missing {
		return err
	}
	stmt, err := tx.Prepare("UPDATE jobs SET to_build=? WHERE build_id=? AND producer=?")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, job := range jobs {
		if _, err = stmt.Exec(job.ToBuild, r.BuildID, job.Producer); err != nil {
			return err
		}
	}
	return nil
}

type QueueItem struct {
	Origin, Flavor, Package, Reason string
	ToBuild                         sql.NullBool
}

type inventoryReader interface {
	Query(string, ...any) (*sql.Rows, error)
}

// Queue visits the immutable inventory in the order of .ports.queued.
// A job retains its original queue position after it finishes.
func Queue(db inventoryReader, buildID int64, visit func(QueueItem)) error {
	rows, err := db.Query("SELECT origin,flavor,pkgname,reason,to_build FROM jobs WHERE build_id=? ORDER BY queue_order", buildID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item QueueItem
		if err = rows.Scan(&item.Origin, &item.Flavor, &item.Package, &item.Reason, &item.ToBuild); err != nil {
			return err
		}
		visit(item)
	}
	return rows.Err()
}

// Remaining follows dependency order, excluding jobs currently on builders.
func Remaining(db inventoryReader, buildID int64, visit func(pkg, status string)) error {
	rows, err := db.Query(`SELECT pkgname,CASE WHEN state='ready' THEN 'ready-to-run' ELSE 'waiting-on-dependency' END
 FROM jobs WHERE build_id=? AND result='queued' AND state<>'running' ORDER BY plan_order`, buildID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pkg, status string
		if err = rows.Scan(&pkg, &status); err != nil {
			return err
		}
		visit(pkg, status)
	}
	return rows.Err()
}
