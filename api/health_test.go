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
