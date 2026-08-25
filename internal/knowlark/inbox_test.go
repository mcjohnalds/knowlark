package knowlark

import (
	"context"
	"io"
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

func snsEvent(messages ...string) events.SNSEvent {
	var event events.SNSEvent
	for _, m := range messages {
		event.Records = append(event.Records, events.SNSEventRecord{
			SNS: events.SNSEntity{Message: m},
		})
	}
	return event
}

func TestTheInboxLogsEveryEmail(t *testing.T) {
	t.Parallel()
	first := "Your Knowlark one-time password is 123456."
	second := "Your Knowlark one-time password is 654321."
	sink := &logSink{}
	event := snsEvent(
		marshalJSON(map[string]string{"content": first}),
		marshalJSON(map[string]string{"content": second}),
	)
	if err := HandleInboxEvent(
		context.Background(), NewLogger(sink), event,
	); err != nil {
		t.Fatal(err)
	}

	lines := sink.lines(t)
	if len(lines) != 2 {
		t.Fatalf("want one line per email, got %v", lines)
	}
	checkLogField(t, lines[0], "msg", first)
	checkLogField(t, lines[1], "msg", second)
}

func TestTheInboxRejectsAMessageThatIsNotJSON(t *testing.T) {
	t.Parallel()
	err := HandleInboxEvent(
		context.Background(), NewLogger(io.Discard), snsEvent("<html>"),
	)
	if err == nil {
		t.Error("the handler took a message that is not JSON")
	}
}
