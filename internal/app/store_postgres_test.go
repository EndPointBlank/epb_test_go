package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// These tests need a real Postgres, so they are skipped unless
// TEST_DATABASE_URL names one (for example
// postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable).
// They do not cover anything in a plain `go test ./...`: the in-memory store
// stands in for Postgres there, and nothing but this file exercises the SQL.
//
// Each test works in a schema of its own that it drops afterwards, so the
// database it is pointed at is left as it was found.
func postgresStore(t *testing.T) (*PostgresStore, string) {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL is not set; the Postgres store is not exercised")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := fmt.Sprintf("epb_test_go_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatalf("creating the test schema: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + name + " CASCADE") })

	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()

	store, err := OpenPostgres(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, u.String()
}

// database/sql's default is no limit at all, so a burst of concurrent requests
// would open a connection each. This is a test application serving a handful of
// rows. Opening the pool dials nothing, so this runs without a database.
func TestThePoolIsBounded(t *testing.T) {
	db, err := openPool("postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if got := db.Stats().MaxOpenConnections; got != maxOpenConns {
		t.Errorf("MaxOpenConnections = %d, want %d (0 means unlimited)", got, maxOpenConns)
	}
	// "A small number" is the requirement, so the number itself is pinned too:
	// raising it past a handful is a decision to make here, not by accident.
	if maxOpenConns < 1 || maxOpenConns > 10 {
		t.Errorf("maxOpenConns = %d, want a small positive bound (1 to 10)", maxOpenConns)
	}
}

// The bound is applied to the pool the store really runs on, not just to a
// helper's. Needs TEST_DATABASE_URL, like the rest of this file.
func TestPostgresStoreRunsOnTheBoundedPool(t *testing.T) {
	store, _ := postgresStore(t)

	if got := store.db.Stats().MaxOpenConnections; got != maxOpenConns {
		t.Errorf("MaxOpenConnections = %d, want %d (0 means unlimited)", got, maxOpenConns)
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPostgresSeedsAnEmptyDatabaseAndOnlyThen(t *testing.T) {
	store, dsn := postgresStore(t)
	ctx := context.Background()

	books, err := store.ListBooks(ctx)
	wantBooks := `[` +
		`{"id":1,"title":"The Great Gatsby","author":"F. Scott Fitzgerald","student_id":1,"teacher_id":1},` +
		`{"id":2,"title":"To Kill a Mockingbird","author":"Harper Lee","student_id":2,"teacher_id":1},` +
		`{"id":3,"title":"1984","author":"George Orwell","student_id":1,"teacher_id":2}]`
	if err != nil || asJSON(t, books) != wantBooks {
		t.Fatalf("seeded books = %s, %v\nwant %s", asJSON(t, books), err, wantBooks)
	}
	computers, err := store.ListComputers(ctx)
	wantComputers := `[` +
		`{"id":1,"description":"Dell Chromebook 3100","brand":"Dell","student_id":1,"teacher_id":1},` +
		`{"id":2,"description":"HP Desktop 400 G9","brand":"HP","student_id":2,"teacher_id":1}]`
	if err != nil || asJSON(t, computers) != wantComputers {
		t.Fatalf("seeded computers = %s, %v\nwant %s", asJSON(t, computers), err, wantComputers)
	}
	groups, err := store.ProjectorsByFacility(ctx)
	wantProjectors := `{` +
		`"Room 101":[{"id":1,"description":"Epson PowerLite 2250U","brand":"Epson","facility":"Room 101"}],` +
		`"Room 102":[{"id":2,"description":"BenQ MH550","brand":"BenQ","facility":"Room 102"}]}`
	if err != nil || asJSON(t, groups) != wantProjectors {
		t.Fatalf("seeded projectors = %s, %v\nwant %s", asJSON(t, groups), err, wantProjectors)
	}

	// Opening again must not seed again.
	again, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if books, _ := again.ListBooks(ctx); len(books) != 3 {
		t.Errorf("reopening seeded again: %d books, want 3", len(books))
	}
}

func TestPostgresAddAndRemoveABook(t *testing.T) {
	store, _ := postgresStore(t)
	ctx := context.Background()

	added, err := store.AddBook(ctx, NewBook{Title: "Dune", Author: "Frank Herbert", StudentID: num(7), TeacherID: num(9)})
	if err != nil {
		t.Fatal(err)
	}
	if added.ID == 0 || added.Title != "Dune" || *added.Author != "Frank Herbert" || *added.StudentID != 7 || *added.TeacherID != 9 {
		t.Errorf("added = %s, want the stored row with student_id 7 and teacher_id 9", asJSON(t, added))
	}
	if _, err := store.AddBook(ctx, NewBook{Title: "Loose", Author: "Nobody"}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.RemoveBook(ctx, added.ID+1); err != nil || !found {
		t.Fatalf("removing the book without ids: found %v, err %v", found, err)
	}

	removed, found, err := store.RemoveBook(ctx, added.ID)
	if err != nil || !found || removed.ID != added.ID || removed.Title != "Dune" {
		t.Errorf("RemoveBook = %+v, %v, %v", removed, found, err)
	}
	if _, found, err := store.RemoveBook(ctx, added.ID); err != nil || found {
		t.Errorf("removing it again = found %v, err %v, want not found and no error", found, err)
	}
	if books, _ := store.ListBooks(ctx); len(books) != 3 {
		t.Errorf("%d books after add and remove, want the 3 seeded", len(books))
	}
}

// An UPDATE writes a new row version at the end of the heap, so a scan with no
// ORDER BY would answer the touched row last. Touching the first row of each
// table makes the order the queries promise observable.
func TestPostgresListsAreOrderedByID(t *testing.T) {
	store, _ := postgresStore(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO projectors (description, brand, facility) VALUES ('Second in 101', 'Acme', 'Room 101')`,
		`UPDATE books SET title = title WHERE id = 1`,
		`UPDATE computers SET description = description WHERE id = 1`,
		`UPDATE projectors SET description = description WHERE id = 1`,
	} {
		if _, err := store.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	books, err := store.ListBooks(ctx)
	if err != nil || len(books) != 3 || books[0].ID != 1 || books[1].ID != 2 || books[2].ID != 3 {
		t.Errorf("books = %s, %v, want ids 1, 2, 3", asJSON(t, books), err)
	}
	computers, err := store.ListComputers(ctx)
	if err != nil || len(computers) != 2 || computers[0].ID != 1 || computers[1].ID != 2 {
		t.Errorf("computers = %s, %v, want ids 1, 2", asJSON(t, computers), err)
	}
	groups, err := store.ProjectorsByFacility(ctx)
	if err != nil || len(groups["Room 101"]) != 2 || groups["Room 101"][0].ID != 1 || groups["Room 101"][1].ID != 3 {
		t.Errorf("projectors = %s, %v, want Room 101 ordered by id 1, 3", asJSON(t, groups), err)
	}
}

func TestPostgresGroupsAProjectorWithNoFacilityUnderTheEmptyName(t *testing.T) {
	store, _ := postgresStore(t)
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, `INSERT INTO projectors (description) VALUES ('Loose')`); err != nil {
		t.Fatal(err)
	}

	groups, err := store.ProjectorsByFacility(ctx)

	if err != nil || len(groups[""]) != 1 || groups[""][0].Description != "Loose" || groups[""][0].Facility != nil || groups[""][0].Brand != nil {
		t.Errorf("groups = %+v, %v, want the loose projector under \"\" with null brand and facility", groups, err)
	}
}

// A database that cannot be reached stops the application from starting, and
// the message must not carry the password it was given.
func TestPostgresAnUnreachableDatabaseIsRefusedWithoutEchoingTheURL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := OpenPostgres(ctx, "postgres://someone:hunter2pw@127.0.0.1:1/nope?sslmode=disable")

	if err == nil {
		t.Fatal("OpenPostgres succeeded against nothing")
	}
	if strings.Contains(err.Error(), "hunter2pw") {
		t.Errorf("the error carries the password: %v", err)
	}
}

// A DSN the driver cannot parse is refused when the store is opened, before
// any connection is tried, and the message must not carry the password in it.
func TestPostgresADSNTheDriverCannotParseIsRefusedWithoutEchoingTheURL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := OpenPostgres(ctx, "postgres://someone:hunter2pw@127.0.0.1:1/nope?sslmode=bogus")

	if err == nil {
		t.Fatal("OpenPostgres accepted a DSN with sslmode=bogus")
	}
	if strings.Contains(err.Error(), "hunter2pw") {
		t.Errorf("the error carries the password: %v", err)
	}
	t.Logf("error: %v", err)
}
