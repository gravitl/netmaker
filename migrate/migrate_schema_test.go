package migrate

import (
	"context"
	"testing"

	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/orchestrator"
	"github.com/gravitl/netmaker/orchestrator/extensions"
	"github.com/gravitl/netmaker/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupMigrationTest(t *testing.T) context.Context {
	t.Helper()
	t.Chdir(t.TempDir())

	require.NoError(t, db.InitializeDB(schema.ListModels()...))
	t.Cleanup(db.CloseDB)

	orchestrator.InitializeRepository(extensions.NewCEFactory())

	return db.WithContext(context.Background())
}

func TestToSQLSchema_RequiresV180(t *testing.T) {
	ctx := setupMigrationTest(t)

	admin := &schema.User{Username: "admin"}
	require.NoError(t, admin.Create(ctx))

	err := ToSQLSchema()
	require.ErrorIs(t, err, ErrMigrationV180Required)

	completed, err := migrationJobCompleted(ctx, migrationJobV185)
	require.NoError(t, err)
	assert.False(t, completed, "v1.8.5 migration must not run before v1.8.0 completes")
}

func TestToSQLSchema_RunsV185AfterV180(t *testing.T) {
	ctx := setupMigrationTest(t)

	admin := &schema.User{Username: "admin"}
	require.NoError(t, admin.Create(ctx))
	require.NoError(t, (&schema.Job{ID: migrationJobV180}).Create(ctx))

	require.NoError(t, ToSQLSchema())

	completed, err := migrationJobCompleted(ctx, migrationJobV185)
	require.NoError(t, err)
	assert.True(t, completed)
}

func TestToSQLSchema_NewDeploymentSkipsV180Check(t *testing.T) {
	ctx := setupMigrationTest(t)

	require.NoError(t, ToSQLSchema())

	completed, err := migrationJobCompleted(ctx, migrationJobV185)
	require.NoError(t, err)
	assert.True(t, completed)
}
