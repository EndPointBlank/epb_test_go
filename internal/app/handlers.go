package app

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"

	endpointblank "github.com/EndPointBlank/end_point_blank_go"
)

// maxBodyBytes bounds a request body the handlers decode.
const maxBodyBytes = 1 << 20

type handlers struct {
	store   Store
	logf    func(string, ...any)
	appName string
}

func (h *handlers) json(w http.ResponseWriter, status int, v any) {
	writeJSON(w, status, v, h.logf)
}

// storeFailed reports a data-layer failure to EndPointBlank, logs it locally,
// and answers a 500 that does not carry the driver's message.
func (h *handlers) storeFailed(w http.ResponseWriter, r *http.Request, err error) {
	endpointblank.ReportError(r.Context(), err)
	h.logf("[app] %s %s: %v", r.Method, r.URL.Path, err)
	h.json(w, http.StatusInternalServerError, map[string]string{"error": "Internal Server Error"})
}

func (h *handlers) whoami(w http.ResponseWriter, _ *http.Request) {
	h.json(w, http.StatusOK, map[string]any{"application": h.appName, "authenticated": true})
}

// raise is the error-tracking probe: it fails on purpose, and the SDK reports
// the panic to intake.
func (h *handlers) raise(http.ResponseWriter, *http.Request) {
	panic(errors.New("This is a test error for error tracking."))
}

func (h *handlers) listBooks(w http.ResponseWriter, r *http.Request) {
	endpointblank.LogInfo(r.Context(), "Fetching books list", nil)
	books, err := h.store.ListBooks(r.Context())
	if err != nil {
		h.storeFailed(w, r, err)
		return
	}
	if books == nil {
		books = []Book{}
	}
	h.json(w, http.StatusOK, map[string]any{"books": books})
}

func (h *handlers) addBook(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title     *string `json:"title"`
		Author    *string `json:"author"`
		StudentID *int    `json:"student_id"`
		TeacherID *int    `json:"teacher_id"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
	// An empty body is an empty object, as with the other applications; it
	// fails validation below, not parsing.
	if err := dec.Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		h.json(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		h.json(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if in.Title == nil || *in.Title == "" || in.Author == nil || *in.Author == "" {
		h.json(w, http.StatusUnprocessableEntity, map[string]string{"error": "title and author are required"})
		return
	}
	// Both are INTEGER columns. A number past 32 bits is well-formed JSON and
	// decodes, and would reach Postgres only to be refused there as a 500: it is
	// the caller's mistake, so it is refused as one.
	for _, id := range []struct {
		name  string
		value *int
	}{{"student_id", in.StudentID}, {"teacher_id", in.TeacherID}} {
		if id.value != nil && (*id.value < math.MinInt32 || *id.value > math.MaxInt32) {
			h.json(w, http.StatusUnprocessableEntity, map[string]string{
				"error": id.name + " must be a whole number from -2147483648 to 2147483647",
			})
			return
		}
	}
	book, err := h.store.AddBook(r.Context(), NewBook{
		Title: *in.Title, Author: *in.Author, StudentID: in.StudentID, TeacherID: in.TeacherID,
	})
	if err != nil {
		h.storeFailed(w, r, err)
		return
	}
	endpointblank.LogInfo(r.Context(), "Added book: "+book.Title, nil)
	h.json(w, http.StatusCreated, map[string]any{"book": book})
}

func (h *handlers) removeBook(w http.ResponseWriter, r *http.Request) {
	// 32 bits: the id column is a SERIAL, and a wider number could only reach
	// the database to be rejected there as a 500.
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 32)
	if err != nil {
		h.json(w, http.StatusBadRequest, map[string]string{"error": "id must be an integer"})
		return
	}
	book, found, err := h.store.RemoveBook(r.Context(), int(id))
	if err != nil {
		h.storeFailed(w, r, err)
		return
	}
	if !found {
		h.json(w, http.StatusNotFound, map[string]string{"error": "Book not found"})
		return
	}
	endpointblank.LogInfo(r.Context(), "Removed book: "+book.Title, nil)
	h.json(w, http.StatusOK, map[string]any{"message": "Book removed", "book": book})
}

func (h *handlers) listComputers(w http.ResponseWriter, r *http.Request) {
	endpointblank.LogInfo(r.Context(), "Fetching computers list", nil)
	computers, err := h.store.ListComputers(r.Context())
	if err != nil {
		h.storeFailed(w, r, err)
		return
	}
	if computers == nil {
		computers = []Computer{}
	}
	h.json(w, http.StatusOK, map[string]any{"computers": computers})
}

func (h *handlers) listProjectors(w http.ResponseWriter, r *http.Request) {
	endpointblank.LogInfo(r.Context(), "Fetching projectors list", nil)
	byFacility, err := h.store.ProjectorsByFacility(r.Context())
	if err != nil {
		h.storeFailed(w, r, err)
		return
	}
	if byFacility == nil {
		byFacility = map[string][]Projector{}
	}
	h.json(w, http.StatusOK, map[string]any{"projectors": byFacility})
}
