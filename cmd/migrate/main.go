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
	if dsqlHost == "" {
		log.Error("DSQL_HOST is not set")
		os.Exit(1)
	}

	pool, err := knowlark.OpenDSQL(ctx, dsqlHost)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	opts := knowlark.MigrateDSQLOptions{
		EnableIndexes: os.Getenv("ENABLE_DSQL_INDEXES") == "true",
	}

	err = knowlark.MigrateDSQL(ctx, pool, log, opts)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}
