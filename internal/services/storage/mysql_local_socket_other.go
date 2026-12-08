//go:build !linux

package storage

import (
	"context"
	mysqlDriver "github.com/go-sql-driver/mysql"
)

func configureManagedMySQLTransport(_ context.Context, _ *MysqlOP, _ *mysqlDriver.Config) (*localMySQLIdentity, error) {
	return nil, nil
}
