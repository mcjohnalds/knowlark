package main

import (
	"context"
	"encoding/json"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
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

	lambda.Start(func(
		ctx context.Context, payload json.RawMessage,
	) (string, error) {
		return knowlark.HandleOpsPayload(ctx, pool, payload)
	})
}
