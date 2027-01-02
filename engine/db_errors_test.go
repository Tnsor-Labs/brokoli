package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestHumanizeDBError(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		hints dbErrorHints
		want  string // a substring the message must contain; "" means not recognized
	}{
		{
			name:  "missing cursor column names the cursor",
			err:   errors.New(`ERROR: column brk_src.updated_at does not exist (SQLSTATE 42703)`),
			hints: dbErrorHints{Role: "source", CursorCol: "updated_at", Table: "customers"},
			want:  `cursor column "updated_at" is no longer in the source table "customers"`,
		},
		{
			name:  "missing key column names the key",
			err:   errors.New(`ERROR: column "id" does not exist`),
			hints: dbErrorHints{Role: "source", KeyCols: []string{"id"}, Table: "orders"},
			want:  `key column "id" is no longer`,
		},
		{
			name:  "mysql unknown column",
			err:   errors.New(`Error 1054: Unknown column 'updated_at' in 'where clause'`),
			hints: dbErrorHints{Role: "source", CursorCol: "updated_at"},
			want:  `cursor column "updated_at"`,
		},
		{
			name:  "missing table",
			err:   errors.New(`ERROR: relation "customers" does not exist (SQLSTATE 42P01)`),
			hints: dbErrorHints{Role: "source", Table: "customers"},
			want:  `source table "customers" was not found`,
		},
		{
			name:  "auth rejected",
			err:   errors.New(`pq: password authentication failed for user "brokoli"`),
			hints: dbErrorHints{Role: "destination"},
			want:  `rejected the connection's credentials`,
		},
		{
			name:  "unreachable",
			err:   errors.New(`dial tcp 10.0.0.1:5432: connect: connection refused`),
			hints: dbErrorHints{Role: "source"},
			want:  `could not reach the source database`,
		},
		{
			name:  "permission",
			err:   errors.New(`ERROR: permission denied for table customers`),
			hints: dbErrorHints{Role: "destination"},
			want:  `does not have permission`,
		},
		{
			name:  "unrecognized stays empty",
			err:   errors.New(`some novel failure nobody has a rule for`),
			hints: dbErrorHints{Role: "source"},
			want:  "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := humanizeDBError(tc.err, tc.hints)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("expected no rewrite, got %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("message %q does not contain %q", got, tc.want)
			}
			// A rewritten message must not leak the raw SQLSTATE noise.
			if strings.Contains(got, "SQLSTATE") {
				t.Fatalf("friendly message leaked raw SQLSTATE: %q", got)
			}
		})
	}
}

func TestRetryClassification(t *testing.T) {
	nonRetryable := []string{
		`ERROR: column brk_src.updated_at does not exist (SQLSTATE 42703)`,
		`ERROR: relation "customers" does not exist`,
		`pq: password authentication failed for user "brokoli"`,
		`ERROR: permission denied for table customers`,
		`ERROR: syntax error at or near "SELCT"`,
	}
	for _, m := range nonRetryable {
		if !isNonRetryableDBError(errors.New(m)) {
			t.Errorf("expected non-retryable: %q", m)
		}
		if plain := fmt.Errorf("step: %w", humanizeOr(errors.New(m), dbErrorHints{Table: "customers"}, "read")); !isNonRetryableDBError(plain) {
			t.Errorf("non-retryable until it is said in plain words: %q", plain)
		}
	}
	transient := []string{
		`dial tcp 10.0.0.1:5432: connect: connection refused`,
		`read tcp: connection reset by peer`,
		`ERROR: deadlock detected`,
		`pq: could not serialize access due to concurrent update`,
		`driver: bad connection`,
	}
	for _, m := range transient {
		if isNonRetryableDBError(errors.New(m)) {
			t.Errorf("transient error must not be non-retryable: %q", m)
		}
		if plain := humanizeOr(errors.New(m), dbErrorHints{Table: "customers"}, "read"); isNonRetryableDBError(plain) {
			t.Errorf("transient until it is said in plain words: %q", plain)
		}
	}
	// The runner's default, a retry, applies to an unknown error.
	if isNonRetryableDBError(errors.New("some novel failure")) {
		t.Error("an unknown error must be retried")
	}
}

func TestHumanizeOrKeepsRawWhenUnrecognized(t *testing.T) {
	err := errors.New("some novel failure")
	wrapped := humanizeOr(err, dbErrorHints{Role: "source"}, "read source high-water mark")
	if !strings.Contains(wrapped.Error(), "read source high-water mark") || !strings.Contains(wrapped.Error(), "some novel failure") {
		t.Fatalf("fallback should keep prefix and raw error: %q", wrapped)
	}
	if !errors.Is(wrapped, err) {
		t.Fatal("fallback should wrap the original error for errors.Is")
	}
}
