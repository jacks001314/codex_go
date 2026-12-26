package chatgptapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	// LocalThreadDeleteEventType is the analytics event the backend requires
	// before an eligible local thread is deleted (Rust #70230).
	LocalThreadDeleteEventType = "codex_local_thread_delete_event"
)

// LocalThreadDeleteEvent is one deletion receipt entry. Request failures carry
// no request data or response body (Rust DeleteRequestError).
type LocalThreadDeleteEvent struct {
	EventType   string                       `json:"event_type"`
	EventParams LocalThreadDeleteEventParams `json:"event_params"`
}

// LocalThreadDeleteEventParams identifies the deleted thread and its owner.
type LocalThreadDeleteEventParams struct {
	ThreadID  string `json:"thread_id"`
	UserID    string `json:"user_id"`
	AccountID string `json:"account_id"`
}

// RecordLocalThreadDeleteRequests requires one 204 acknowledgment for all
// eligible threads before any local deletion (Rust #70230).
func (c *CloudClient) RecordLocalThreadDeleteRequests(ctx context.Context, threadIDs []string, userID, accountID string) error {
	if c == nil {
		return errors.New("cloud client is nil")
	}
	events := make([]LocalThreadDeleteEvent, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		events = append(events, LocalThreadDeleteEvent{
			EventType: LocalThreadDeleteEventType,
			EventParams: LocalThreadDeleteEventParams{
				ThreadID:  threadID,
				UserID:    userID,
				AccountID: accountID,
			},
		})
	}
	body, err := json.Marshal(map[string]any{"events": events})
	if err != nil {
		return err
	}
	target := strings.TrimRight(c.baseURL, "/") + "/codex/analytics-events/events"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for key, values := range c.headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	if c.runtimeAuth != nil {
		runtimeHeaders, err := c.runtimeAuth.HeadersForDestination(ctx, target)
		if err != nil {
			return err
		}
		for key, values := range runtimeHeaders {
			request.Header.Del(key)
			for _, value := range values {
				request.Header.Add(key, value)
			}
		}
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.httpClient.Do(request)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return context.DeadlineExceeded
		}
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusNoContent {
		return &HTTPStatusError{
			Method:     http.MethodPost,
			URL:        target,
			Status:     response.Status,
			StatusCode: response.StatusCode,
		}
	}
	return nil
}

// DeleteRequestErrorKind classifies a failed deletion receipt without exposing
// request or response bodies (Rust DeleteRequestError).
func DeleteRequestErrorKind(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) && statusErr != nil {
		switch {
		case statusErr.StatusCode >= 400 && statusErr.StatusCode < 500:
			return "http_4xx"
		case statusErr.StatusCode >= 500 && statusErr.StatusCode < 600:
			return "http_5xx"
		default:
			return "unexpected_status"
		}
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "transport"
}

func (e *LocalThreadDeleteEvent) String() string {
	return fmt.Sprintf("%s:%s", e.EventType, e.EventParams.ThreadID)
}
