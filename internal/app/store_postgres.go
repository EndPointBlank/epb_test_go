package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	// The pgx database/sql driver, registered as "pgx".
	_ "github.com/jackc/pgx/v5/stdlib"
)

// PostgresStore is the Store the application runs on. Like its siblings it
// provisions its own tables and seeds them when they are empty, so a fresh
// database needs nothing but to exist.
type PostgresStore struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS books (
  id         SERIAL PRIMARY KEY,
  title      TEXT NOT NULL,
  author     TEXT,
  student_id INTEGER,
  teacher_id INTEGER
);
CREATE TABLE IF NOT EXISTS computers (
  id          SERIAL PRIMARY KEY,
  description TEXT NOT NULL,
  brand       TEXT,
  student_id  INTEGER,
  teacher_id  INTEGER
);
CREATE TABLE IF NOT EXISTS projectors (
  id          SERIAL PRIMARY KEY,
  description TEXT NOT NULL,
  brand       TEXT,
  facility    TEXT
);`

// maxOpenConns bounds the pool. database/sql's default is no limit, so a burst
// of concurrent requests would open a connection each; this is a test
// application serving a handful of rows. Requests past the bound wait for a
// connection (the query's own context still cancels the wait).
const maxOpenConns = 5

// OpenPostgres connects, provisions and seeds. A failure is returned, never
// logged and swallowed: an application that cannot reach its database must not
// start and answer 500 to every authorized request.
func OpenPostgres(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	db, err := openPool(databaseURL)
	if err != nil {
		// With the pgx driver sql.Open does not parse the DSN (a malformed one
		// fails at the ping in setup, where pgx redacts the password), so this
		// branch is not expected to run and no test reaches it. It states a
		// fixed message rather than the driver's, in case a driver ever quotes
		// the DSN, which carries the password.
		return nil, errors.New("could not open the database: the DATABASE_URL was not accepted by the driver")
	}
	s := &PostgresStore{db: db}
	if err := s.setup(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("database setup failed: %w", err)
	}
	return s, nil
}

// openPool returns the bounded connection pool. It does not connect: with the
// pgx driver nothing is dialled until the first use.
func openPool(databaseURL string) (*sql.DB, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxOpenConns)
	return db, nil
}

func (s *PostgresStore) setup(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return err
	}
	seeds := []struct{ table, insert string }{
		{"books", `INSERT INTO books (title, author, student_id, teacher_id) VALUES
			('The Great Gatsby', 'F. Scott Fitzgerald', 1, 1),
			('To Kill a Mockingbird', 'Harper Lee', 2, 1),
			('1984', 'George Orwell', 1, 2)`},
		{"computers", `INSERT INTO computers (description, brand, student_id, teacher_id) VALUES
			('Dell Chromebook 3100', 'Dell', 1, 1),
			('HP Desktop 400 G9', 'HP', 2, 1)`},
		{"projectors", `INSERT INTO projectors (description, brand, facility) VALUES
			('Epson PowerLite 2250U', 'Epson', 'Room 101'),
			('BenQ MH550', 'BenQ', 'Room 102')`},
	}
	for _, seed := range seeds {
		var count int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+seed.table).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if _, err := s.db.ExecContext(ctx, seed.insert); err != nil {
				return err
			}
		}
	}
	return nil
}

// Close releases the pool.
func (s *PostgresStore) Close() error { return s.db.Close() }

// ListBooks returns every book, by id.
func (s *PostgresStore) ListBooks(ctx context.Context) ([]Book, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, title, author, student_id, teacher_id FROM books ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	books := []Book{}
	for rows.Next() {
		var b Book
		if err := rows.Scan(&b.ID, &b.Title, &b.Author, &b.StudentID, &b.TeacherID); err != nil {
			return nil, err
		}
		books = append(books, b)
	}
	return books, rows.Err()
}

// AddBook inserts and returns the new row.
func (s *PostgresStore) AddBook(ctx context.Context, n NewBook) (Book, error) {
	var b Book
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO books (title, author, student_id, teacher_id) VALUES ($1, $2, $3, $4)
		 RETURNING id, title, author, student_id, teacher_id`,
		n.Title, n.Author, n.StudentID, n.TeacherID,
	).Scan(&b.ID, &b.Title, &b.Author, &b.StudentID, &b.TeacherID)
	return b, err
}

// RemoveBook deletes and returns the row, or reports false when there is none.
func (s *PostgresStore) RemoveBook(ctx context.Context, id int) (Book, bool, error) {
	var b Book
	err := s.db.QueryRowContext(ctx,
		`DELETE FROM books WHERE id = $1 RETURNING id, title, author, student_id, teacher_id`, id,
	).Scan(&b.ID, &b.Title, &b.Author, &b.StudentID, &b.TeacherID)
	if errors.Is(err, sql.ErrNoRows) {
		return Book{}, false, nil
	}
	if err != nil {
		return Book{}, false, err
	}
	return b, true, nil
}

// ListComputers returns every computer, by id.
func (s *PostgresStore) ListComputers(ctx context.Context) ([]Computer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, description, brand, student_id, teacher_id FROM computers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	computers := []Computer{}
	for rows.Next() {
		var c Computer
		if err := rows.Scan(&c.ID, &c.Description, &c.Brand, &c.StudentID, &c.TeacherID); err != nil {
			return nil, err
		}
		computers = append(computers, c)
	}
	return computers, rows.Err()
}

// ProjectorsByFacility groups the projectors by facility, ordered by facility
// then id within each group.
func (s *PostgresStore) ProjectorsByFacility(ctx context.Context) (map[string][]Projector, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, description, brand, facility FROM projectors ORDER BY facility, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := map[string][]Projector{}
	for rows.Next() {
		var p Projector
		if err := rows.Scan(&p.ID, &p.Description, &p.Brand, &p.Facility); err != nil {
			return nil, err
		}
		key := ""
		if p.Facility != nil {
			key = *p.Facility
		}
		groups[key] = append(groups[key], p)
	}
	return groups, rows.Err()
}
