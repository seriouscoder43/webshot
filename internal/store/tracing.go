package store

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	sql "github.com/seriouscoder43/webshot/sql"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// queryTracer maps embedded SQL to stable statement names for span naming.
// Spans carry the database and statement name while arguments stay in the driver.
type queryTracer struct {
	tracer   trace.Tracer
	database string
	names    map[string]string
}

func newQueryTracer(tracer trace.Tracer, database string) *queryTracer {
	names := map[string]string{
		"begin":                      "begin",
		"commit":                     "commit",
		"rollback":                   "rollback",
		"show transaction_read_only": "check_writable",
	}
	files, err := fs.Glob(sql.Files, "query/"+database+"/*.sql")
	if err != nil {
		panic(err)
	}
	for _, file := range files {
		b, err := sql.Files.ReadFile(file)
		if err != nil {
			panic(err)
		}
		names[queryKey(string(b))] = strings.TrimSuffix(path.Base(file), ".sql")
	}

	return &queryTracer{
		tracer:   tracer,
		database: database,
		names:    names,
	}
}

// sqlc rewrites named parameters but keeps the first-line annotation.
// Only known files supply span names, even if a query includes a comment.
func queryKey(statement string) string {
	if strings.HasPrefix(statement, "-- name: ") {
		header, _, _ := strings.Cut(statement, "\n")
		return header
	}
	return statement
}

func (t *queryTracer) TraceQueryStart(
	ctx context.Context,
	_ *pgx.Conn,
	data pgx.TraceQueryStartData,
) context.Context {
	name := t.names[queryKey(data.SQL)]
	if name == "" {
		name = "query"
	}

	ctx, _ = t.tracer.Start(
		ctx,
		"postgresql."+name,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system.name", "postgresql"),
			attribute.String("db.namespace", t.database),
			attribute.String("db.query.summary", name),
		),
	)

	return ctx
}

func (t *queryTracer) TraceQueryEnd(
	ctx context.Context,
	_ *pgx.Conn,
	data pgx.TraceQueryEndData,
) {
	err := data.Err
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}

	telemetry.End(trace.SpanFromContext(ctx), err)
}

func (t *queryTracer) TraceAcquireStart(
	ctx context.Context,
	_ *pgxpool.Pool,
	_ pgxpool.TraceAcquireStartData,
) context.Context {
	ctx, _ = t.tracer.Start(
		ctx,
		"postgresql.acquire",
		trace.WithAttributes(attribute.String("db.namespace", t.database)),
	)
	return ctx
}

func (t *queryTracer) TraceAcquireEnd(
	ctx context.Context,
	_ *pgxpool.Pool,
	data pgxpool.TraceAcquireEndData,
) {
	telemetry.End(trace.SpanFromContext(ctx), data.Err)
}
