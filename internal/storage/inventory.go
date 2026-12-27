package storage

import (
	"database/sql"
	_ "embed"
	"fmt"
	"strconv"
	"strings"
)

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

//go:embed completed.sql
var completedSQL string

// LegacyRow is one .poudriere.ports.* record after resolving display names.
type LegacyRow struct {
	Kind, Origin, Package, Fields string
}

func (r LegacyRow) String() string {
	line := r.Origin + " " + r.Package
	if r.Kind != "fetched" {
		line += " " + r.Fields
	}
	return line
}

// Project keeps a lost worker's two public records in order. SQLite and
// the scheduler still have one terminal outcome for this job.
func (o Result) Project(origin, pkg, blocked string, emit func(LegacyRow) error) error {
	row := LegacyRow{Kind: o.Kind, Origin: origin, Package: pkg}
	detail := strings.ReplaceAll(strings.ReplaceAll(o.Detail, "\n", " "), "\r", " ")
	switch o.Kind {
	case "built", "failed":
		if o.LostCompletion() {
			if err := emit(LegacyRow{"built", origin, pkg, strconv.Itoa(o.Elapsed)}); err != nil {
				return err
			}
		}
		row.Fields = strings.TrimSpace(detail + " " + strconv.Itoa(o.Elapsed))
	case "skipped":
		row.Fields = blocked
	case "fetched":
	case "ignored", "inspected":
		row.Fields = detail
	default:
		return fmt.Errorf("invalid outcome %q", o.Kind)
	}
	return emit(row)
}

// Completed visits the public rows in commit order for reports and crash repair.
func Completed(db inventoryReader, id int64, visit func(LegacyRow, int)) error {
	rows, err := db.Query(completedSQL, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var origin, flavor, pkg, blocked string
		var result Result
		var impact int
		if err = rows.Scan(&origin, &flavor, &pkg, &result.Kind, &result.Detail, &result.Elapsed, &blocked, &impact); err != nil {
			return err
		}
		if flavor != "" {
			origin += "@" + flavor
		}
		if err = result.Project(origin, pkg, blocked, func(row LegacyRow) error {
			visit(row, impact)
			return nil
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}
