package knowlark

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/aws/aws-lambda-go/events"
)

func HandleInboxEvent(
	ctx context.Context, log *slog.Logger, event events.SNSEvent,
) error {
	for _, record := range event.Records {
		var notification struct {
			Content string `json:"content"`
		}
		err := json.Unmarshal([]byte(record.SNS.Message), &notification)
		if err != nil {
			return err
		}
		log.InfoContext(ctx, notification.Content)
	}
	return nil
}
