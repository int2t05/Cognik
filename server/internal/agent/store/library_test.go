package store

import (
	"cognik/internal/shared/pkg/identity"
	"path/filepath"
	"testing"
)

func TestLibrarySurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.db")
	db, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	thread, err := db.CreateThread(identity.WithLibrary(t.Context(), 37), 11, "restricted")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err := db.GetThread(t.Context(), thread.ID, 11)
	if err != nil || got.LibraryID != 37 {
		t.Fatal(got, err)
	}
}
