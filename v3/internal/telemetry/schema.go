package telemetry

import (
	"database/sql"
	"fmt"
	"strings"
)

// Operational store schema version 1 and its hard resource envelope.
const (
	StoreSchemaVersion = 1

	StorePageSize       = 4096
	StoreMaxPageCount   = 4096
	StoreMaxMainBytes   = int64(StorePageSize * StoreMaxPageCount) // 16 MiB
	StoreMaxWALBytes    = int64(3 << 20)                           // 3 MiB
	StoreMaxAuxBytes    = int64(1 << 20)                           // 1 MiB
	StoreMaxTotalBytes  = int64(20 << 20)                          // 20 MiB
	StoreHighWaterMain  = int64(14 << 20)
	StoreHighWaterWAL   = int64(2 << 20)
	StoreWALSizeLimit   = 3145728
	StoreWALAutocheckpt = 128
	StoreBusyTimeoutMs  = 250
	StoreBucketMs       = int64(300000)
	StoreRawRetentionMs = int64(24 * 60 * 60 * 1000)
	StoreRetentionMs    = int64(14 * 24 * 60 * 60 * 1000)
)

type storeTable struct {
	name string
	ddl  string
}

// storeTables is the exact version-1 DDL from the master specification.
// SQLite stores the original CREATE statement text, so schema verification can
// compare the normalized definitions and reject altered or extra objects.
var storeTables = []storeTable{
	{
		name: "samples",
		ddl: `CREATE TABLE samples(machine TEXT NOT NULL, bucket_ms INTEGER NOT NULL,
 step_ms INTEGER NOT NULL CHECK(step_ms IN (0,300000)), at_ms INTEGER NOT NULL,
 n INTEGER NOT NULL CHECK(n>0), role TEXT NOT NULL, online INTEGER NOT NULL,
 heartbeat_ms INTEGER NOT NULL, total_mib INTEGER NOT NULL, free_mib INTEGER NOT NULL,
 cpu REAL NOT NULL, load REAL NOT NULL, disk REAL NOT NULL, other REAL NOT NULL,
 runs_json BLOB NOT NULL, PRIMARY KEY(machine,step_ms,bucket_ms)) WITHOUT ROWID`,
	},
	{
		name: "heartbeats",
		ddl: `CREATE TABLE heartbeats(project TEXT NOT NULL, bucket_ms INTEGER NOT NULL,
 at_ms INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(project,bucket_ms)) WITHOUT ROWID`,
	},
	{
		name: "subscriptions",
		ddl: `CREATE TABLE subscriptions(seat TEXT PRIMARY KEY, at_ms INTEGER NOT NULL,
 remaining INTEGER CHECK(remaining BETWEEN 0 AND 100), status TEXT NOT NULL,
 mac BLOB NOT NULL) WITHOUT ROWID`,
	},
	{
		name: "lease_heartbeats",
		ddl: `CREATE TABLE lease_heartbeats(lease_ref TEXT NOT NULL, bucket_ms INTEGER NOT NULL,
 at_ms INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(lease_ref,bucket_ms)) WITHOUT ROWID`,
	},
	{
		name: "reconcile_ticks",
		ddl: `CREATE TABLE reconcile_ticks(project TEXT NOT NULL, bucket_ms INTEGER NOT NULL,
 at_ms INTEGER NOT NULL, n INTEGER NOT NULL, live INTEGER NOT NULL,
 PRIMARY KEY(project,bucket_ms)) WITHOUT ROWID`,
	},
	{
		name: "quota_snapshots",
		ddl: `CREATE TABLE quota_snapshots(seat TEXT NOT NULL, bucket_ms INTEGER NOT NULL,
 at_ms INTEGER NOT NULL, remaining INTEGER CHECK(remaining BETWEEN 0 AND 100),
 status TEXT NOT NULL, PRIMARY KEY(seat,bucket_ms)) WITHOUT ROWID`,
	},
	{
		name: "telemetry_meta",
		ddl: `CREATE TABLE telemetry_meta(singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 generation TEXT NOT NULL, revision INTEGER NOT NULL, lost INTEGER NOT NULL,
 maintenance_ms INTEGER NOT NULL) STRICT`,
	},
}

type storeQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// createStoreSchema creates every table and seeds the singleton metadata row.
// It must run inside the initial transaction after page_size and auto_vacuum
// have been set on an empty database.
func createStoreSchema(tx *sql.Tx, generation string) error {
	for _, t := range storeTables {
		if _, err := tx.Exec(t.ddl); err != nil {
			return storeError(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO telemetry_meta(singleton,generation,revision,lost,maintenance_ms) VALUES(1,?,0,0,0)`, generation); err != nil {
		return storeError(err)
	}
	if _, err := tx.Exec(`PRAGMA user_version=1`); err != nil {
		return storeError(err)
	}
	return nil
}

func normalizeDDL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// verifyStoreSchema checks the exact object set and definitions. Missing,
// extra, altered or unsupported objects fail closed as corrupt/incompatible.
func verifyStoreSchema(q storeQueryer) error {
	var version int
	if err := q.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return storeError(err)
	}
	if version != StoreSchemaVersion {
		return fmt.Errorf("%w: unsupported schema version %d", ErrCorrupt, version)
	}

	rows, err := q.Query(`SELECT type,name,sql FROM sqlite_master WHERE name NOT GLOB 'sqlite_*' ORDER BY type,name`)
	if err != nil {
		return storeError(err)
	}
	defer rows.Close()

	expected := make(map[string]string, len(storeTables))
	for _, t := range storeTables {
		expected[t.name] = normalizeDDL(t.ddl)
	}
	seen := 0
	for rows.Next() {
		var typ, name string
		var def sql.NullString
		if err := rows.Scan(&typ, &name, &def); err != nil {
			return storeError(err)
		}
		if typ != "table" {
			return fmt.Errorf("%w: unexpected %s object", ErrCorrupt, typ)
		}
		want, ok := expected[name]
		if !ok || !def.Valid || normalizeDDL(def.String) != want {
			return fmt.Errorf("%w: schema mismatch for %s", ErrCorrupt, safeSchemaName(name))
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		return storeError(err)
	}
	if seen != len(expected) {
		return fmt.Errorf("%w: incomplete schema (%d/%d tables)", ErrCorrupt, seen, len(expected))
	}
	return nil
}

func safeSchemaName(name string) string {
	if len(name) > 64 {
		name = name[:64]
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "object"
		}
	}
	return name
}

func verifyPragmaInt(q storeQueryer, pragma string, want int) error {
	var got int
	if err := q.QueryRow(`PRAGMA ` + pragma).Scan(&got); err != nil {
		return storeError(err)
	}
	if got != want {
		return fmt.Errorf("%w: pragma %s=%d, want %d", ErrCorrupt, pragma, got, want)
	}
	return nil
}

func verifyPragmaString(q storeQueryer, pragma, want string) error {
	var got string
	if err := q.QueryRow(`PRAGMA ` + pragma).Scan(&got); err != nil {
		return storeError(err)
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("%w: pragma %s=%q, want %q", ErrCorrupt, pragma, got, want)
	}
	return nil
}

func verifyQuickCheck(q storeQueryer) error {
	rows, err := q.Query(`PRAGMA quick_check`)
	if err != nil {
		return storeError(err)
	}
	defer rows.Close()
	first := true
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return storeError(err)
		}
		if !strings.EqualFold(result, "ok") {
			return fmt.Errorf("%w: integrity check failed", ErrCorrupt)
		}
		first = false
	}
	if err := rows.Err(); err != nil {
		return storeError(err)
	}
	if first {
		return fmt.Errorf("%w: integrity check returned no rows", ErrCorrupt)
	}
	return nil
}
