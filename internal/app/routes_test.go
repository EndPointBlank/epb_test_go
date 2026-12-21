package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestListBooks(t *testing.T) {
	a := startApp(t, newIntake(t))

	got := a.get(t, "/books")

	if got.Status != 200 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}
	want := `{"books":[` +
		`{"id":1,"title":"The Great Gatsby","author":"F. Scott Fitzgerald","student_id":1,"teacher_id":1},` +
		`{"id":2,"title":"To Kill a Mockingbird","author":"Harper Lee","student_id":2,"teacher_id":1},` +
		`{"id":3,"title":"1984","author":"George Orwell","student_id":1,"teacher_id":2}]}`
	if compact(t, got.Raw) != want {
		t.Errorf("body\n got %s\nwant %s", compact(t, got.Raw), want)
	}
	if ct := got.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestAddBook(t *testing.T) {
	a := startApp(t, newIntake(t))

	got := a.do(t, request{Method: "POST", Path: "/books", Body: `{"title":"Dune","author":"Frank Herbert","student_id":3,"teacher_id":2}`})

	if got.Status != 201 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}
	want := `{"book":{"id":4,"title":"Dune","author":"Frank Herbert","student_id":3,"teacher_id":2}}`
	if compact(t, got.Raw) != want {
		t.Errorf("body\n got %s\nwant %s", compact(t, got.Raw), want)
	}
	if titles := a.store.bookTitles(); titles[len(titles)-1] != "Dune" {
		t.Errorf("the book was not stored: %v", titles)
	}
}

func TestAddBookValidation(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantError  string
	}{
		{"no title", `{"author":"a"}`, 422, "title and author are required"},
		{"no author", `{"title":"t"}`, 422, "title and author are required"},
		{"empty strings", `{"title":"","author":""}`, 422, "title and author are required"},
		// One field at a time: with both empty, deleting either check still
		// answers 422 from the other.
		{"empty title only", `{"title":"","author":"a"}`, 422, "title and author are required"},
		{"empty author only", `{"title":"t","author":""}`, 422, "title and author are required"},
		{"empty object", `{}`, 422, "title and author are required"},
		{"empty body", ``, 422, "title and author are required"},
		{"malformed JSON", `{"title":`, 400, "invalid JSON"},
		{"not an object", `["t","a"]`, 400, "invalid JSON"},
		{"a second JSON value", `{"title":"t","author":"a"}{"title":"u","author":"b"}`, 400, "invalid JSON"},
		{"trailing garbage", `{"title":"t","author":"a"} nope`, 400, "invalid JSON"},
		// The decoder reads at most maxBodyBytes, so a longer body is cut off
		// mid-object and fails as malformed JSON, not as a stored book.
		{"a body over the size limit", `{"title":"t","author":"a"` + strings.Repeat(" ", maxBodyBytes) + `}`, 400, "invalid JSON"},
		{"student_id of the wrong type", `{"title":"t","author":"a","student_id":"one"}`, 400, "invalid JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := startApp(t, newIntake(t))
			before := len(a.store.bookTitles())

			got := a.do(t, request{Method: "POST", Path: "/books", Body: tc.body})

			if got.Status != tc.status {
				t.Fatalf("status = %d, want %d: %s", got.Status, tc.status, got.Raw)
			}
			if msg, _ := got.json(t)["error"].(string); !strings.Contains(msg, tc.wantError) {
				t.Errorf("error = %q, want it to contain %q", msg, tc.wantError)
			}
			if len(a.store.bookTitles()) != before {
				t.Error("a rejected book was stored")
			}
		})
	}
}

// student_id and teacher_id are INTEGER columns. A whole number past 32 bits is
// well-formed JSON, so it decodes; without a check it reaches Postgres, which
// refuses it, and the caller is answered a 500 for their own mistake. Each case
// differs from a valid book in exactly one field.
func TestAddBookIdsThatDoNotFitTheColumnAre422(t *testing.T) {
	for _, tc := range []struct{ name, body, field string }{
		{"student_id one past the top", `{"title":"t","author":"a","student_id":2147483648}`, "student_id"},
		{"student_id one past the bottom", `{"title":"t","author":"a","student_id":-2147483649}`, "student_id"},
		{"teacher_id one past the top", `{"title":"t","author":"a","teacher_id":2147483648}`, "teacher_id"},
		{"teacher_id one past the bottom", `{"title":"t","author":"a","teacher_id":-2147483649}`, "teacher_id"},
		{"student_id far past 32 bits", `{"title":"t","author":"a","student_id":99999999999}`, "student_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := startApp(t, newIntake(t))
			before := len(a.store.bookTitles())

			got := a.do(t, request{Method: "POST", Path: "/books", Body: tc.body})

			if got.Status != 422 {
				t.Fatalf("status = %d, want 422: %s", got.Status, got.Raw)
			}
			if msg, _ := got.json(t)["error"].(string); !strings.Contains(msg, tc.field) || !strings.Contains(msg, "2147483647") {
				t.Errorf("error = %q, want it to name %s and the range", msg, tc.field)
			}
			if len(a.store.bookTitles()) != before {
				t.Error("a rejected book was stored")
			}
		})
	}
}

// The edges of the range are valid: the check must refuse the numbers past
// them, not the numbers on them.
func TestAddBookIdsAtTheEdgesOfTheColumnAreAccepted(t *testing.T) {
	for _, tc := range []struct {
		name, body, field string
		want              float64
	}{
		{"student_id at the top", `{"title":"t","author":"a","student_id":2147483647}`, "student_id", 2147483647},
		{"student_id at the bottom", `{"title":"t","author":"a","student_id":-2147483648}`, "student_id", -2147483648},
		{"teacher_id at the top", `{"title":"t","author":"a","teacher_id":2147483647}`, "teacher_id", 2147483647},
		{"teacher_id at the bottom", `{"title":"t","author":"a","teacher_id":-2147483648}`, "teacher_id", -2147483648},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := startApp(t, newIntake(t))

			got := a.do(t, request{Method: "POST", Path: "/books", Body: tc.body})

			if got.Status != 201 {
				t.Fatalf("status = %d, want 201: %s", got.Status, got.Raw)
			}
			book, _ := got.json(t)["book"].(map[string]any)
			if book[tc.field] != tc.want {
				t.Errorf("%s = %v, want %v", tc.field, book[tc.field], tc.want)
			}
		})
	}
}

func TestRemoveBook(t *testing.T) {
	a := startApp(t, newIntake(t))

	got := a.do(t, request{Method: "DELETE", Path: "/books/2"})

	if got.Status != 200 {
		t.Fatalf("status = %d: %s", got.Status, got.Raw)
	}
	// Key order is not part of the contract, so compare the decoded values.
	var gotBody, wantBody any
	if err := json.Unmarshal([]byte(got.Raw), &gotBody); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, got.Raw)
	}
	want := `{"message":"Book removed","book":{"id":2,"title":"To Kill a Mockingbird","author":"Harper Lee","student_id":2,"teacher_id":1}}`
	_ = json.Unmarshal([]byte(want), &wantBody)
	if !reflect.DeepEqual(gotBody, wantBody) {
		t.Errorf("body\n got %s\nwant %s", got.Raw, want)
	}
	if strings.Join(a.store.bookTitles(), "|") != "The Great Gatsby|1984" {
		t.Errorf("books after removal: %v", a.store.bookTitles())
	}
}

func TestRemoveABookThatIsNotThere(t *testing.T) {
	a := startApp(t, newIntake(t))

	got := a.do(t, request{Method: "DELETE", Path: "/books/99"})

	if got.Status != 404 || got.json(t)["error"] != "Book not found" {
		t.Errorf("got %d %s, want 404 Book not found", got.Status, got.Raw)
	}
}

// Express hands NaN to the database here and answers a 500 from the driver's
// error; an id that is not a number is the caller's mistake and says so.
func TestRemoveABookWithAnIdThatIsNotANumberIs400(t *testing.T) {
	// 2147483648 fits an int64 but not the SERIAL column, so only a 32-bit parse
	// stops it before it reaches the database.
	for _, id := range []string{"abc", "1.5", "1e3", "2147483648", "99999999999999999999"} {
		t.Run(id, func(t *testing.T) {
			a := startApp(t, newIntake(t))

			got := a.do(t, request{Method: "DELETE", Path: "/books/" + id})

			if got.Status != 400 || got.json(t)["error"] != "id must be an integer" {
				t.Errorf("got %d %s, want 400 id must be an integer", got.Status, got.Raw)
			}
			if len(a.store.bookTitles()) != 3 {
				t.Error("a request with a bad id changed the data")
			}
		})
	}
}

func TestListComputers(t *testing.T) {
	a := startApp(t, newIntake(t))

	got := a.get(t, "/computers")

	want := `{"computers":[` +
		`{"id":1,"description":"Dell Chromebook 3100","brand":"Dell","student_id":1,"teacher_id":1},` +
		`{"id":2,"description":"HP Desktop 400 G9","brand":"HP","student_id":2,"teacher_id":1}]}`
	if got.Status != 200 || compact(t, got.Raw) != want {
		t.Errorf("got %d %s\nwant %s", got.Status, got.Raw, want)
	}
}

func TestListProjectorsGroupedByFacility(t *testing.T) {
	a := startApp(t, newIntake(t))

	got := a.get(t, "/projectors")

	want := `{"projectors":{` +
		`"":[{"id":3,"description":"Loose","brand":null,"facility":null}],` +
		`"Room 101":[{"id":1,"description":"Epson PowerLite 2250U","brand":"Epson","facility":"Room 101"}],` +
		`"Room 102":[{"id":2,"description":"BenQ MH550","brand":"BenQ","facility":"Room 102"}]}}`
	if got.Status != 200 || compact(t, got.Raw) != want {
		t.Errorf("got %d %s\nwant %s", got.Status, got.Raw, want)
	}
}

// A store failure is the server's fault: it is reported, logged, and answered
// as a 500 that does not leak the driver's message.
func TestAStoreFailureIsReportedLoggedAnd500(t *testing.T) {
	routes := []request{
		{Method: "GET", Path: "/books"},
		{Method: "POST", Path: "/books", Body: `{"title":"t","author":"a"}`},
		{Method: "DELETE", Path: "/books/1"},
		{Method: "GET", Path: "/computers"},
		{Method: "GET", Path: "/projectors"},
	}
	for _, rq := range routes {
		t.Run(rq.Method+" "+rq.Path, func(t *testing.T) {
			in := newIntake(t)
			a := startApp(t, in)
			a.store.failWith = errors.New("pq: password authentication failed for user \"secret-user\"")

			got := a.do(t, rq)

			if got.Status != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500: %s", got.Status, got.Raw)
			}
			if compact(t, got.Raw) != `{"error":"Internal Server Error"}` {
				t.Errorf("body = %s: the driver's message must not reach the caller", got.Raw)
			}
			if !strings.Contains(a.logs.text(), "password authentication failed") {
				t.Errorf("the failure was not logged: %q", a.logs.text())
			}
			errs := in.records(t, "errors")
			if len(errs) != 1 || !strings.Contains(errs[0]["message"].(string), "password authentication failed") {
				t.Errorf("error records = %v, want the failure reported to EndPointBlank", errs)
			}
		})
	}
}

// A store that has nothing may hand back nil slices and maps. The wire says
// "none" with an empty collection, never null: a client iterating a null
// breaks where an empty list does not.
type emptyStore struct{ *memoryStore }

func (emptyStore) ListBooks(context.Context) ([]Book, error)         { return nil, nil }
func (emptyStore) ListComputers(context.Context) ([]Computer, error) { return nil, nil }
func (emptyStore) ProjectorsByFacility(context.Context) (map[string][]Projector, error) {
	return nil, nil
}

func TestNothingToListIsEmptyNotNull(t *testing.T) {
	in := newIntake(t)
	a := startApp(t, in)
	srvApp := New(testConfig(in.URL), emptyStore{newMemoryStore()}, a.logs.logf)
	srv := httptest.NewServer(srvApp.Handler)
	defer srv.Close()

	for path, want := range map[string]string{
		"/books":      `{"books":[]}`,
		"/computers":  `{"computers":[]}`,
		"/projectors": `{"projectors":{}}`,
	} {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Host = testHost
		req.Header.Set("Accept", "application/vnd.api.v1+json")
		req.Header.Set("Authorization", "Basic Y2FsbGVyOnB3")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || compact(t, string(raw)) != want {
			t.Errorf("GET %s = %d %s, want 200 %s", path, res.StatusCode, raw, want)
		}
	}
}
