package main

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

func TestLogTheEmail(t *testing.T) {
	email := "From: Cram MCP <no-reply@cram.test>\r\n" +
		"To: test@cram.test\r\n" +
		"Subject: Your Cram one-time password\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n\r\n" +
		"Your Cram one-time password is 123456.\r\n\r\n" +
		"The password expires in 10 minutes.\r\n\r\n" +
		"If you did not ask to sign in, ignore this message.\r\n"
	sink := &logSink{}
	event := events.SNSEvent{Records: []events.SNSEventRecord{{
		SNS: events.SNSEntity{Message: marshalJSON(map[string]string{
			"content": email,
		})},
	}}}
	if err := handleInboxEvent(
		context.Background(), newLogger(sink), event,
	); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sink.buf.String(), "password is 123456") {
		t.Error("the handler logged no email")
	}
}
