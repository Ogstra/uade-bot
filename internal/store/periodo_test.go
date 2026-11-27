package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// The same materia can be offered in the regular term and in summer, and a
// student may want both. The search identity therefore includes the period.
func TestSearchIdentityAllowsTheSameMateriaInEachPeriod(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`INSERT INTO users(discord_user_id,created_at,updated_at) VALUES('u1',1,1)`); err != nil {
		t.Fatal(err)
	}
	insert := func(periodo string) error {
		_, err := db.Exec(`INSERT INTO jobs(discord_user_id,filtros_json,materia_code,periodo,status,created_at) VALUES('u1','{}','3.1.050',?,'active',1)`, periodo)
		return err
	}
	if err = insert("cuatrimestre"); err != nil {
		t.Fatal(err)
	}
	if err = insert("verano"); err != nil {
		t.Fatalf("summer search rejected next to the regular-term one: %v", err)
	}
	if err = insert("verano"); err == nil {
		t.Fatal("a second summer search for the same materia was accepted")
	}
}

// The migration runs on every start. With the old identity, its dedupe step
// would delete the summer search as a "duplicate" of the regular-term one on
// the next restart -- data loss on a plain reboot. It must survive restarts.
func TestRestartsNeverDeleteTheOtherPeriodsSearch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "periodos.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO users(discord_user_id,created_at,updated_at) VALUES('u1',1,1);
		INSERT INTO jobs(discord_user_id,filtros_json,materia_code,periodo,status,created_at) VALUES
		 ('u1','{"materiaCodigo":"3.1.050"}','3.1.050','cuatrimestre','active',1),
		 ('u1','{"materiaCodigo":"3.1.050","periodo":"verano"}','3.1.050','verano','active',2);`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	for restart := 0; restart < 3; restart++ {
		db, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err = db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if n != 2 {
			t.Fatalf("restart %d: %d searches left, want both periods kept", restart, n)
		}
	}
}

// A database from before periods existed upgrades in place: every existing
// search is the regular term, and a summer search stored only in the JSON is
// recognized as summer.
func TestMigrationBackfillsThePeriodFromStoredFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`
		CREATE TABLE users (discord_user_id TEXT PRIMARY KEY, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
		CREATE TABLE jobs (id INTEGER PRIMARY KEY, discord_user_id TEXT NOT NULL REFERENCES users(discord_user_id), filtros_json TEXT NOT NULL, materia_code TEXT, channel_id TEXT, guild_id TEXT, label TEXT, status TEXT, created_at INTEGER);
		CREATE UNIQUE INDEX idx_jobs_search_identity ON jobs(discord_user_id, COALESCE(guild_id, ''), materia_code) WHERE materia_code IS NOT NULL;
		INSERT INTO users VALUES ('u1',1,1);
		INSERT INTO jobs VALUES
		 (1,'u1','{"materiaCodigo":"3.1.050"}','3.1.050',NULL,NULL,'old','active',1),
		 (2,'u1','{"materiaCodigo":"3.4.071","periodo":"Verano"}','3.4.071',NULL,NULL,'summer','active',2),
		 (3,'u1','{"materiaCodigo":"3.4.072","periodo":"mri"}','3.4.072',NULL,NULL,'intensive','active',3);`)
	if err != nil {
		t.Fatal(err)
	}
	legacy.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	periodOf := func(id int) string {
		var p string
		if err := db.QueryRow(`SELECT periodo FROM jobs WHERE id=?`, id).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if got := periodOf(1); got != "cuatrimestre" {
		t.Fatalf("legacy search period = %q, want cuatrimestre", got)
	}
	if got := periodOf(2); got != "verano" {
		t.Fatalf("summer search period = %q, want verano", got)
	}
	if got := periodOf(3); got != "mri" {
		t.Fatalf("MRI search period = %q, want mri", got)
	}
	// The old three-column index is gone, or the pair could never coexist.
	if _, err = db.Exec(`INSERT INTO jobs(discord_user_id,filtros_json,materia_code,periodo,status,created_at) VALUES('u1','{}','3.1.050','verano','active',3)`); err != nil {
		t.Fatalf("old identity index still enforced: %v", err)
	}
}
