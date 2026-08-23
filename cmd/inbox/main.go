package main

import (
	"context"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/mcjohnalds/cram-mcp/internal/cram"
)

func main() {
	log := cram.NewLogger(os.Stdout)

	lambda.Start(func(ctx context.Context, event events.SNSEvent) error {
		return cram.HandleInboxEvent(ctx, log, event)
	})
}
