package migrate

import (
	"context"
	"errors"

	"github.com/gravitl/netmaker/schema"
	"gorm.io/gorm"
)

const (
	migrationJobV180 = "migration-v1.8.0"
	migrationJobV185 = "migration-v1.8.5"

	migrationJobInitializeTenants = "initialize-tenants"
)

func migrationJobCompleted(ctx context.Context, jobID string) (bool, error) {
	job := &schema.Job{ID: jobID}
	err := job.Get(ctx)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
