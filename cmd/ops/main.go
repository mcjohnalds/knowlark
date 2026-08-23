package main

import (
	"context"
	"encoding/json"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/mcjohnalds/cram-mcp/internal/cram"
)

func main() {
	log := cram.NewLogger(os.Stdout)
	ctx := context.Background()

	dsqlHost := os.Getenv("DSQL_HOST")
	if dsqlHost == "" {
		log.Error("DSQL_HOST not set")
		os.Exit(1)
	}

	pool, err := cram.OpenDSQL(ctx, dsqlHost)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	lambda.Start(func(
		ctx context.Context, payload json.RawMessage,
	) (string, error) {
		return cram.HandleOpsPayload(ctx, pool, log, payload)
	})
}
