package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/store"
)

// probedStore fails a health check that reads pipelines.
type probedStore struct {
	store.Store
	t    *testing.T
	ping error
}

func (s probedStore) Ping(context.Context) error { return s.ping }

func (s probedStore) ListPipelines() ([]models.Pipeline, error) {
	s.t.Error("the health check loaded every pipeline")
	return nil, nil
}

func TestHealthAsksOnlyWhetherTheDatabaseAnswers(t *testing.T) {
	health := func(ping error) (int, string) {
		rec := httptest.NewRecorder()
		HealthHandler(probedStore{newDashboardTestStore(t), t, ping})(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		return rec.Code, rec.Body.String()
	}
	if code, body := health(nil); code != http.StatusOK || !strings.Contains(body, `"healthy"`) {
		t.Errorf("a database that answers: %d %s", code, body)
	}
	code, body := health(errors.New("dial tcp 10.0.0.7:5432: user=brokoli refused"))
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"unhealthy"`) {
		t.Errorf("a database that does not: %d %s", code, body)
	}
	if strings.Contains(body, "10.0.0.7") {
		t.Errorf("anyone may call this, and it names the database: %s", body)
	}
}

// The liveness address answers while the database does not: whoever restarts
// the process on its answer would end the runs in it for nothing. It needs no
// account, and no number of probes uses it up.
func TestLivenessDoesNotDependOnTheDatabase(t *testing.T) {
	b := newAgentBed(t)
	away := probedStore{b.s, t, errors.New("connection refused")}
	if err := b.users.db.Close(); err != nil { // the accounts are in the same database
		t.Fatal(err)
	}
	api := NewServer(0, away, b.eng, nil, nil, b.users, nil, nil)
	t.Cleanup(func() { close(api.evictDone) })
	for name, srv := range map[string]*Server{
		"api":                 api,
		"scheduler or worker": NewMinimalServer(0, away, b.eng, nil),
	} {
		get := func(path string) int {
			rec := httptest.NewRecorder()
			srv.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			return rec.Code
		}
		for range 1000 {
			if code := get("/health/live"); code != http.StatusOK {
				t.Fatalf("%s: the process answers, and its liveness is %d", name, code)
			}
		}
		if code := get("/health"); code != http.StatusServiceUnavailable {
			t.Errorf("%s: /health is %d without a database, want 503", name, code)
		}
	}
}
