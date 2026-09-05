package main

import (
	"context"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"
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

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}

	cfg, err := knowlark.LoadServerConfig(ctx, awsCfg)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}

	pool, err := knowlark.OpenDSQL(ctx, dsqlHost, dsqlSchema)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	handler := knowlark.NewMux(cfg, pool, sesv2.NewFromConfig(awsCfg), log)
	lambda.Start(httpadapter.NewV2(handler).ProxyWithContext)
}
