package main

import (
	"context"
	"io"
	"slices"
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
	first := "Your Cram one-time password is 123456."
	second := "Your Cram one-time password is 654321."
	sink := &logSink{}
	event := snsEvent(
		marshalJSON(map[string]string{"content": first}),
		marshalJSON(map[string]string{"content": second}),
	)
	if err := handleInboxEvent(
		context.Background(), newLogger(sink), event,
	); err != nil {
		t.Fatal(err)
	}

	got := summarizeLogs(sink.lines(t))
	want := []string{"INFO " + first, "INFO " + second}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestTheInboxRejectsAMessageThatIsNotJSON(t *testing.T) {
	t.Parallel()
	err := handleInboxEvent(
		context.Background(), newLogger(io.Discard), snsEvent("<html>"),
	)
	if err == nil {
		t.Error("the handler took a message that is not JSON")
	}
}
