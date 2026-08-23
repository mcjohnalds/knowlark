package main

import (
	"context"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/mcjohnalds/knowlark/internal/knowlark"
)

func main() {
	log := knowlark.NewLogger(os.Stdout)

	lambda.Start(func(ctx context.Context, event events.SNSEvent) error {
		return knowlark.HandleInboxEvent(ctx, log, event)
	})
}
