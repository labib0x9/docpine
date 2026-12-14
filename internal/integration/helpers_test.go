//go:build integration

package integration

import (
	"database/sql/driver"

	"github.com/lib/pq"
)

func pqArray(values []string) driver.Valuer { return pq.Array(values) }
