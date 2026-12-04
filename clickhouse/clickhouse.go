package clickhouse

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/gravitl/netmaker/servercfg"
)

type ctxKey string

const clickhouseCtxKey ctxKey = "clickhouse"

var ch clickhouse.Conn

var ErrConnNotFound = errors.New("no connection in context")

//go:embed initdb.d/02_create_flows_table.sql
var createFlowsTableScript string

//go:embed initdb.d/03_create_connections_table.sql
var createConnectionsTableScript string

//go:embed initdb.d/04_create_connections_mv.sql
var createConnectionsMVScript string

//go:embed initdb.d/05_create_connections_final_view.sql
var createConnectionsFinalViewScript string

//go:embed initdb.d/06_create_sessions_table.sql
var createSessionsTableScript string

//go:embed initdb.d/07_create_sessions_mv.sql
var createSessionsMVScript string

//go:embed initdb.d/08_create_sessions_view.sql
var createSessionsViewScript string

// initScripts run in order on Initialize; later ones depend on the earlier ones.
var initScripts = []struct {
	name   string
	script string
}{
	{"flows table", createFlowsTableScript},
	{"connections table", createConnectionsTableScript},
	{"connections materialized view", createConnectionsMVScript},
	{"connections_final view", createConnectionsFinalViewScript},
	{"sessions table", createSessionsTableScript},
	{"sessions materialized view", createSessionsMVScript},
	{"sessions view", createSessionsViewScript},
}

func Initialize() error {
	if ch != nil {
		return nil
	}

	if !servercfg.IsClickHouseConfigured() {
		return errors.New("missing clickhouse config")
	}

	config := servercfg.GetClickHouseConfig()

	chConn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{fmt.Sprintf("%s:%d", config.Host, config.Port)},
		Auth: clickhouse.Auth{
			Database: config.Database,
			Username: config.Username,
			Password: config.Password,
		},
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, s := range initScripts {
		if err := chConn.Exec(ctx, s.script); err != nil {
			_ = chConn.Close()
			return fmt.Errorf("failed to create clickhouse %s: %w", s.name, err)
		}
	}

	ch = chConn
	return nil
}

// IsConnected returns whether a clickhouse connection
// has been established via Initialize.
func IsConnected() bool {
	return ch != nil
}

// WithContext returns a new context with the clickhouse
// connection instance.
//
// Ensure Initialize has been called before using
// this function.
//
// To extract the clickhouse connection use the FromContext
// function.
func WithContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, clickhouseCtxKey, ch)
}

// Middleware to auto-inject the clickhouse connection instance
// in a request's context.
//
// Ensure Initialize has been called before using this
// middleware.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(WithContext(r.Context())))
	})
}

// FromContext extracts the clickhouse connection instance from
// the given context.
//
// Returns the connection and an error if one does not exist.
func FromContext(ctx context.Context) (clickhouse.Conn, error) {
	if ch == nil {
		return nil, ErrConnNotFound
	}

	ch, ok := ctx.Value(clickhouseCtxKey).(clickhouse.Conn)
	if !ok {
		return nil, ErrConnNotFound
	}

	return ch, nil
}

// Close closes a connection to the clickhouse database
// (if one exists). It panics if any error
// occurs.
func Close() {
	if ch == nil {
		return
	}

	err := ch.Close()
	if err != nil {
		panic(err)
	}

	ch = nil
}
