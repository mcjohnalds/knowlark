package main

import (
	"context"
	"fmt"
	"net/http"
	"os"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/mcjohnalds/knowlark/internal/knowlark"
)

func main() {
	log := knowlark.NewLogger(os.Stdout)
	ctx := context.Background()

	port := os.Getenv("PORT")
	dsqlHost := os.Getenv("DSQL_HOST")
	dsqlSchema := os.Getenv("DSQL_SCHEMA")
	if port == "" || dsqlHost == "" || dsqlSchema == "" {
		log.Error("PORT, DSQL_HOST, and DSQL_SCHEMA must be set")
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
	fmt.Printf("Serving Knowlark on http://localhost:%s\n", port)
	if err := http.ListenAndServe(":"+port, handler); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}
