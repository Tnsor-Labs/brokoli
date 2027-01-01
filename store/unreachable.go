package store

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Unreachable reports whether err means that the database did not answer, or
// ended the connection because it stops, starts or has no place for another
// one. What was asked of it did not happen, so the same may be tried again
// when it is back.
func Unreachable(err error) bool {
	if err == nil {
		return false
	}
	if _, unsure := errors.AsType[*commitError](err); unsure {
		return false
	}
	if said, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch said.Code {
		case "57P01", "57P02", "57P03", "53300":
			return true
		}
		return strings.HasPrefix(said.Code, "08")
	}
	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	return errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// commitError is a commit without an answer: it may have happened.
type commitError struct{ error }

func (e *commitError) Unwrap() error { return e.error }

func committed(err error) error {
	if Unreachable(err) {
		return &commitError{fmt.Errorf("commit, which may have happened: %w", err)}
	}
	return err
}
