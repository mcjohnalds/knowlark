package knowlark

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const redditClickCookie = "knowlark-reddit-click"

const redditEventsURL = "https://ads-api.reddit.com/api/v3/pixels/" +
	"a2_jmxq80al8ovh/conversion_events"

func withRedditClickIdMiddleware(
	cfg *ServerConfig, next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isHomeOrStart := r.URL.Path == "/" || r.URL.Path == "/start"
		if r.Method == http.MethodGet && isHomeOrStart {
			id := r.URL.Query().Get("rdt_cid")
			if id != "" && len(id) <= 512 {
				http.SetCookie(w, &http.Cookie{
					Name:  redditClickCookie,
					Value: base64.RawURLEncoding.EncodeToString([]byte(id)),
					Path:  "/", MaxAge: 28 * 24 * 60 * 60,
					Secure:   strings.HasPrefix(cfg.baseURL, "https://"),
					HttpOnly: true, SameSite: http.SameSiteLaxMode,
				})
				addLog(r.Context(), "reddit_click_id_present", true)
				addLog(r.Context(), "reddit_click_id_hash",
					hashAuthorizationCode(id))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func sendRedditStartEvent(
	r *http.Request, cfg *ServerConfig, event startEvent,
) error {
	clickId := ""
	if cookie, err := r.Cookie(redditClickCookie); err == nil {
		value, err := base64.RawURLEncoding.DecodeString(cookie.Value)
		if err == nil && len(value) <= 512 {
			clickId = string(value)
		}
	}
	addLog(r.Context(), "reddit_conversion_id", event.ID)
	addLog(r.Context(), "reddit_click_id_present", clickId != "")
	if clickId != "" {
		addLog(r.Context(), "reddit_click_id_hash",
			hashAuthorizationCode(clickId))
	}
	if cfg.redditToken == "" {
		addLog(r.Context(), "reddit_status", "disabled")
		return nil
	}
	payload := map[string]any{
		"data": map[string]any{
			"events": []any{map[string]any{
				"event_at":         event.At,
				"action_source":    "WEBSITE",
				"event_source_url": cfg.baseURL + "/start",
				"type":             map[string]string{"tracking_type": "LEAD"},
				"click_id":         clickId,
				"user": map[string]string{
					"ip_address": readRedditClientIP(r),
					"user_agent": r.UserAgent(),
				},
				"metadata": map[string]string{
					"conversion_id": event.ID,
				},
			}},
		},
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		redditEventsURL, strings.NewReader(marshalJSON(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.redditToken)
	req.Header.Set("Content-Type", "application/json")
	res, err := cfg.fetch.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8192))
	addLog(r.Context(), "reddit_response_status", res.StatusCode)
	if err != nil || res.StatusCode < 200 || res.StatusCode >= 300 {
		addLog(r.Context(), "reddit_status", "failed")
		return fmt.Errorf("Reddit conversion failed: HTTP %d", res.StatusCode)
	}
	var result struct {
		Data struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	err = json.Unmarshal(body, &result)
	if err != nil || result.Data.Message == "" {
		addLog(r.Context(), "reddit_status", "invalid response")
		return errors.New("invalid Reddit conversion response")
	}
	addLog(r.Context(), "reddit_status", "accepted")
	addLog(r.Context(), "reddit_response_message", result.Data.Message)
	return nil
}

func readRedditClientIP(r *http.Request) string {
	address := r.Header.Get("CloudFront-Viewer-Address")
	if address == "" {
		address = r.RemoteAddr
	}
	if host, _, err := net.SplitHostPort(address); err == nil {
		address = host
	}
	if ip := net.ParseIP(address); ip != nil {
		return ip.String()
	}
	return ""
}
