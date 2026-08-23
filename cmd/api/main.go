package main

import (
	"context"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"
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

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}

	cfg, err := cram.LoadServerConfig(ctx, awsCfg)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}

	pool, err := cram.OpenDSQL(ctx, dsqlHost)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	handler := cram.NewMux(cfg, pool, sesv2.NewFromConfig(awsCfg), log)
	lambda.Start(httpadapter.NewV2(handler).ProxyWithContext)
}
