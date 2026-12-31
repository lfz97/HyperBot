package sqlitex

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"gorm.io/gorm"
)

type testParent struct {
	ID   string `gorm:"primaryKey"`
	Name string `gorm:"not null"`
}

type testChild struct {
	ID       string     `gorm:"primaryKey"`
	ParentID string     `gorm:"not null;index"`
	Parent   testParent `gorm:"foreignKey:ParentID;references:ID;constraint:OnDelete:RESTRICT"`
}

func TestOpenFilePermissionsPragmasAndMigrateIdempotency(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "test.db")
	db, err := Open(dbPath, &testParent{}, &testChild{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(dbPath)
		if err != nil {
			t.Fatalf("stat db: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("db perm = %o, want 0600", perm)
		}
	}

	var journalMode string
	if err := db.Raw("PRAGMA journal_mode").Scan(&journalMode).Error; err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	var foreignKeys int
	if err := db.Raw("PRAGMA foreign_keys").Scan(&foreignKeys).Error; err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}

	if err := db.Create(&testParent{ID: "p1", Name: "alpha"}).Error; err != nil {
		t.Fatalf("insert parent: %v", err)
	}
	if err := Close(db); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dbPath, &testParent{}, &testChild{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = Close(reopened) })

	var got testParent
	if err := reopened.First(&got, "id = ?", "p1").Error; err != nil {
		t.Fatalf("query persisted parent: %v", err)
	}
	if got.Name != "alpha" {
		t.Fatalf("got parent name = %q, want alpha", got.Name)
	}
}

func TestOpenTranslateErrorsAndMemory(t *testing.T) {
	db, err := Open(":memory:", &testParent{}, &testChild{})
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = Close(db) })

	if err := db.Create(&testParent{ID: "p1", Name: "alpha"}).Error; err != nil {
		t.Fatalf("insert parent: %v", err)
	}
	if err := db.Create(&testParent{ID: "p1", Name: "dup"}).Error; !errors.Is(err, gorm.ErrDuplicatedKey) {
		t.Fatalf("duplicate insert err = %v, want ErrDuplicatedKey", err)
	}
	if err := db.Create(&testChild{ID: "c1", ParentID: "missing"}).Error; !errors.Is(err, gorm.ErrForeignKeyViolated) {
		t.Fatalf("fk violation err = %v, want ErrForeignKeyViolated", err)
	}
	if err := Close(nil); err != nil {
		t.Fatalf("Close(nil) = %v, want nil", err)
	}
	if _, err := Open("   "); err == nil {
		t.Fatal("Open(blank) expected error")
	}
}
