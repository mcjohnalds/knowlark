package knowlark

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRedditClickPersistence(t *testing.T) {
	t.Parallel()
	cfg := &ServerConfig{baseURL: "https://knowlark.com"}
	h := withRedditClickIdMiddleware(cfg, http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	for _, path := range []string{"/", "/start"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path+"?rdt_cid=a%2Bb", nil))
		cookies := w.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("cookies = %v", cookies)
		}
		cookie := cookies[0]
		value, err := base64.RawURLEncoding.DecodeString(cookie.Value)
		if err != nil {
			t.Fatal(err)
		}
		if string(value) != "a+b" {
			t.Fatalf("click ID = %q", value)
		}
		if !cookie.HttpOnly || !cookie.Secure {
			t.Fatalf("missing cookie security flags: %v", cookie)
		}
		if cookie.SameSite != http.SameSiteLaxMode {
			t.Fatalf("SameSite = %v", cookie.SameSite)
		}
		if cookie.MaxAge != 28*24*60*60 {
			t.Fatalf("MaxAge = %d", cookie.MaxAge)
		}
		if cookie.Path != "/" {
			t.Fatalf("Path = %q", cookie.Path)
		}
		r := httptest.NewRequest("GET", "/start", nil)
		r.AddCookie(cookie)
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if len(w.Result().Cookies()) != 0 {
			t.Fatal("navigation overwrote the click ID")
		}
	}
	for _, path := range []string{
		"/?rdt_cid=", "/?rdt_cid=" + strings.Repeat("a", 513),
		"/site.js?rdt_cid=ignored",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if len(w.Result().Cookies()) != 0 {
			t.Fatalf("unexpected cookie for %s", path)
		}
	}
}

type redditTestPayload struct {
	Data struct {
		Events []redditTestEvent `json:"events"`
	} `json:"data"`
}

type redditTestEvent struct {
	At       int64             `json:"event_at"`
	ClickId  string            `json:"click_id"`
	Source   string            `json:"action_source"`
	URL      string            `json:"event_source_url"`
	Type     map[string]string `json:"type"`
	User     map[string]string `json:"user"`
	Metadata map[string]string `json:"metadata"`
}

func TestRedditStartEventPayload(t *testing.T) {
	t.Parallel()
	cfg, recorder := newRedditTestConfig(http.StatusOK)
	event := startEvent{
		ID: "2b3bc19f-89fc-4b5f-8eb7-cdf747cf65f8",
		At: cfg.clock.Now().UnixMilli(),
	}
	err := sendRedditStartEvent(newRedditTestRequest(event), cfg, event)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorder.events) != 1 {
		t.Fatalf("events = %d, want 1", len(recorder.events))
	}
	if recorder.url != redditEventsURL {
		t.Fatalf("wrong endpoint: %s", recorder.url)
	}
	if recorder.authorization != "Bearer test-token" {
		t.Fatal("wrong authorization")
	}
	e := recorder.events[0]
	if e.At != cfg.clock.Now().UnixMilli() {
		t.Errorf("wrong event timestamp")
	}
	if e.ClickId != "ad-click" {
		t.Errorf("wrong click ID")
	}
	if e.Source != "WEBSITE" {
		t.Errorf("wrong action source")
	}
	if e.Type["tracking_type"] != "LEAD" {
		t.Errorf("wrong tracking type")
	}
	if e.URL != "https://knowlark.com/start" {
		t.Errorf("wrong source URL")
	}
	if e.User["ip_address"] != "198.51.100.4" {
		t.Errorf("wrong client IP")
	}
	if e.User["user_agent"] != "test-browser" {
		t.Errorf("wrong user agent")
	}
	if e.Metadata["conversion_id"] != event.ID {
		t.Errorf("wrong conversion ID")
	}
}

func TestRedditStartEventRetryPreservesPayload(t *testing.T) {
	t.Parallel()
	cfg, recorder := newRedditTestConfig(http.StatusOK)
	event := startEvent{
		ID: "2b3bc19f-89fc-4b5f-8eb7-cdf747cf65f8",
		At: cfg.clock.Now().UnixMilli(),
	}
	err := sendRedditStartEvent(newRedditTestRequest(event), cfg, event)
	if err != nil {
		t.Fatal(err)
	}
	cfg.clock.(*testClock).advance(time.Second)
	err = sendRedditStartEvent(newRedditTestRequest(event), cfg, event)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorder.events) != 2 {
		t.Fatalf("events = %d, want 2", len(recorder.events))
	}
	if !reflect.DeepEqual(recorder.events[0], recorder.events[1]) {
		t.Fatal("retry changed the conversion payload")
	}
}

func TestRedditStartEventErrors(t *testing.T) {
	t.Parallel()
	for _, status := range []int{400, 429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			cfg, _ := newRedditTestConfig(status)
			event := startEvent{
				ID: "2b3bc19f-89fc-4b5f-8eb7-cdf747cf65f8",
				At: cfg.clock.Now().UnixMilli(),
			}
			r := newRedditTestRequest(event)
			if err := sendRedditStartEvent(r, cfg, event); err == nil {
				t.Fatal("expected a Reddit API error")
			}
		})
	}
}

func newRedditTestConfig(status int) (*ServerConfig, *redditRecorder) {
	recorder := &redditRecorder{status: status}
	cfg := &ServerConfig{
		baseURL: "https://knowlark.com", clock: newTestClock(),
		redditToken: "test-token",
		fetch:       &http.Client{Transport: recorder},
	}
	return cfg, recorder
}

func newRedditTestRequest(event startEvent) *http.Request {
	r := httptest.NewRequest(
		"POST", "/events/start", strings.NewReader(marshalJSON(event)),
	)
	r.Header.Set("Origin", "https://knowlark.com")
	r.Header.Set("User-Agent", "test-browser")
	r.Header.Set("CloudFront-Viewer-Address", "198.51.100.4:1234")
	r.Header.Set("X-Forwarded-For", "203.0.113.99")
	r.AddCookie(&http.Cookie{
		Name:  redditClickCookie,
		Value: base64.RawURLEncoding.EncodeToString([]byte("ad-click")),
	})
	return r
}

type redditRecorder struct {
	status        int
	url           string
	authorization string
	events        []redditTestEvent
}

func (r *redditRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.url = req.URL.String()
	r.authorization = req.Header.Get("Authorization")
	var payload redditTestPayload
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		return nil, err
	}
	r.events = append(r.events, payload.Data.Events...)
	body := `{"data":{"message":"Successfully processed 1 conversion events."}}`
	return &http.Response{
		StatusCode: r.status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}, nil
}
