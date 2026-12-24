package metrics

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskDistributionCollector_CollectErrorsLogged(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	collector := NewTaskDistributionCollector(db)

	descCh := make(chan *prometheus.Desc, 1)
	collector.Describe(descCh)
	require.Len(t, descCh, 1)

	mock.ExpectQuery("SELECT p.slug").WillReturnError(errors.New("db query failed"))
	ch := make(chan prometheus.Metric, 4)
	collector.Collect(ch)
	assert.Empty(t, ch)
	assert.Contains(t, buf.String(), "task-distribution-collector query failed")

	buf.Reset()
	rows := sqlmock.NewRows([]string{"slug", "name", "assignee_type", "cnt"}).
		AddRow(nil, "Open", "agent", 2)
	mock.ExpectQuery("SELECT p.slug").WillReturnRows(rows)
	collector.Collect(ch)
	assert.Empty(t, ch)
	assert.Contains(t, buf.String(), "task-distribution-collector scan failed")
	require.NoError(t, mock.ExpectationsWereMet())
}
