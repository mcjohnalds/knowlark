package main

import (
	"context"
	"os"

	"github.com/mcjohnalds/knowlark/internal/knowlark"
)

func main() {
	log := knowlark.NewLogger(os.Stdout)
	ctx := context.Background()

	dsqlHost := os.Getenv("DSQL_HOST")
	dsqlSchema := os.Getenv("DSQL_SCHEMA")
	if dsqlHost == "" || dsqlSchema == "" {
		log.Error("DSQL_HOST and DSQL_SCHEMA must be set")
		os.Exit(1)
	}

	pool, err := knowlark.OpenDSQL(ctx, dsqlHost, dsqlSchema)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	opts := knowlark.MigrateDSQLOptions{
		Schema:        dsqlSchema,
		EnableIndexes: os.Getenv("ENABLE_DSQL_INDEXES") == "true",
	}

	err = knowlark.MigrateDSQL(ctx, pool, log, opts)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}
