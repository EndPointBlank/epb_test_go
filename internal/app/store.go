package app

import "context"

// Book is a row of the books table. Optional columns are pointers so a NULL
// is rendered as null, as the siblings do, and never as a zero value.
type Book struct {
	ID        int     `json:"id"`
	Title     string  `json:"title"`
	Author    *string `json:"author"`
	StudentID *int    `json:"student_id"`
	TeacherID *int    `json:"teacher_id"`
}

// NewBook is what POST /books accepts.
type NewBook struct {
	Title     string
	Author    string
	StudentID *int
	TeacherID *int
}

// Computer is a row of the computers table.
type Computer struct {
	ID          int     `json:"id"`
	Description string  `json:"description"`
	Brand       *string `json:"brand"`
	StudentID   *int    `json:"student_id"`
	TeacherID   *int    `json:"teacher_id"`
}

// Projector is a row of the projectors table.
type Projector struct {
	ID          int     `json:"id"`
	Description string  `json:"description"`
	Brand       *string `json:"brand"`
	Facility    *string `json:"facility"`
}

// Store is the application's data. The handlers depend on this and nothing
// else, so the whole route surface can be exercised without a database.
type Store interface {
	ListBooks(ctx context.Context) ([]Book, error)
	AddBook(ctx context.Context, b NewBook) (Book, error)
	// RemoveBook reports false, with no error, when there is no such book.
	RemoveBook(ctx context.Context, id int) (Book, bool, error)
	ListComputers(ctx context.Context) ([]Computer, error)
	// ProjectorsByFacility groups by facility, keyed by its name. A projector
	// with no facility is grouped under the empty string.
	ProjectorsByFacility(ctx context.Context) (map[string][]Projector, error)
	Close() error
}
