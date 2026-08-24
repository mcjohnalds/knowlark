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

type terminalMailer struct{}

func (terminalMailer) SendEmail(
	_ context.Context,
	in *sesv2.SendEmailInput,
	_ ...func(*sesv2.Options),
) (*sesv2.SendEmailOutput, error) {
	for _, to := range in.Destination.ToAddresses {
		fmt.Printf("email to %s:\n%s\n",
			to, *in.Content.Simple.Body.Text.Data)
	}
	return &sesv2.SendEmailOutput{}, nil
}

func main() {
	log := knowlark.NewLogger(os.Stdout)
	ctx := context.Background()

	port := os.Getenv("PORT")
	dsqlHost := os.Getenv("DSQL_HOST")
	if port == "" || dsqlHost == "" {
		log.Error("PORT and DSQL_HOST must be set")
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

	pool, err := knowlark.OpenDSQL(ctx, dsqlHost)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	handler := knowlark.NewMux(cfg, pool, terminalMailer{}, log)
	fmt.Printf("Serving Knowlark on http://localhost:%s\n", port)
	if err := http.ListenAndServe(":"+port, handler); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}
