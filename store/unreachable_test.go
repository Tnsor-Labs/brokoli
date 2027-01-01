package store

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestUnreachable(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable&connect_timeout=2")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	nothingThere := db.Ping()
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"nothing listens":       {nothingThere, true},
		"it stops":              {fmt.Errorf("begin: %w", &pgconn.PgError{Code: "57P01"}), true},
		"it starts":             {&pgconn.PgError{Code: "57P03"}, true},
		"no place":              {&pgconn.PgError{Code: "53300"}, true},
		"the connection ended":  {fmt.Errorf("exec: %w", io.ErrUnexpectedEOF), true},
		"no error":              {nil, false},
		"no such row":           {sql.ErrNoRows, false},
		"a broken rule":         {&pgconn.PgError{Code: "23505"}, false},
		"a statement cancelled": {&pgconn.PgError{Code: "57014"}, false},
		"something else":        {errors.New("connection refused"), false},
		"a commit unanswered":   {fmt.Errorf("store: %w", committed(io.ErrUnexpectedEOF)), false},
	} {
		if got := Unreachable(c.err); got != c.want {
			t.Errorf("%s (%v): %v, want %v", name, c.err, got, c.want)
		}
	}
	if broken := errors.New("x"); committed(broken) != broken || committed(nil) != nil {
		t.Error("a commit that was answered is changed")
	}
}
