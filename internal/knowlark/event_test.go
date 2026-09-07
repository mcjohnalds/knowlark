package knowlark

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStartEventDelivery(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	event := startEvent{
		ID: "2b3bc19f-89fc-4b5f-8eb7-cdf747cf65f8",
		At: clock.Now().UnixMilli(),
	}
	var received []startEvent
	s := &siteServer{
		baseURL: "https://knowlark.com", clock: clock,
		sendStartEvent: func(_ *http.Request, event startEvent) error {
			received = append(received, event)
			return nil
		},
	}
	w := httptest.NewRecorder()
	s.handleStartEvent(w, newStartEventTestRequest(event))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", w.Code)
	}
	if len(received) != 1 {
		t.Fatalf("received %d events, want 1", len(received))
	}
	if received[0] != event {
		t.Fatalf("event = %+v, want %+v", received[0], event)
	}
}

func TestStartEventDeliveryFailure(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	s := &siteServer{
		baseURL: "https://knowlark.com", clock: clock,
		sendStartEvent: func(*http.Request, startEvent) error {
			return errors.New("delivery failed")
		},
	}
	event := startEvent{
		ID: "2b3bc19f-89fc-4b5f-8eb7-cdf747cf65f8",
		At: clock.Now().UnixMilli(),
	}
	w := httptest.NewRecorder()
	s.handleStartEvent(w, newStartEventTestRequest(event))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
}

func newStartEventTestRequest(event startEvent) *http.Request {
	r := httptest.NewRequest(
		"POST", "/events/start", strings.NewReader(marshalJSON(event)),
	)
	r.Header.Set("Origin", "https://knowlark.com")
	return r
}

func TestRejectsInvalidStartEvent(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	s := &siteServer{
		baseURL: "https://knowlark.com", clock: clock,
		sendStartEvent: func(*http.Request, startEvent) error {
			t.Fatal("invalid event reached the sender")
			return nil
		},
	}
	for _, c := range []struct {
		origin string
		id     string
		at     time.Time
		want   int
	}{
		{origin: "https://evil.example", want: 403},
		{origin: "https://knowlark.com", id: "bad", at: clock.Now(), want: 400},
		{origin: "https://knowlark.com",
			id: "2b3bc19f-89fc-4b5f-8eb7-cdf747cf65f8",
			at: clock.Now().Add(-25 * time.Hour), want: 400},
		{origin: "https://knowlark.com",
			id: "2b3bc19f-89fc-4b5f-8eb7-cdf747cf65f8",
			at: clock.Now().Add(2 * time.Minute), want: 400},
	} {
		r := httptest.NewRequest("POST", "/events/start", strings.NewReader(
			marshalJSON(map[string]any{"id": c.id, "at": c.at.UnixMilli()}),
		))
		r.Header.Set("Origin", c.origin)
		w := httptest.NewRecorder()
		s.handleStartEvent(w, r)
		if w.Code != c.want {
			t.Fatalf("status = %d, want %d", w.Code, c.want)
		}
	}
}
