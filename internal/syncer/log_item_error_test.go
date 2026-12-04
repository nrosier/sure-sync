package syncer

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"sure-sync/internal/sure"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestLogItemErrorAPIError(t *testing.T) {
	buf := captureLog(t)
	err := fmt.Errorf("wrapped: %w", &sure.APIError{
		Status: 422, Method: "POST", Path: "/api/v1/trades", Message: `{"error":"Security is required"}`,
	})
	logItemError(entityTrade, err)
	out := buf.String()
	for _, want := range []string{"entity=trade", "method=POST", "path=/api/v1/trades", "status=422", "Security is required"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q: %s", want, out)
		}
	}
}

func TestLogItemErrorDecodeErrorNamesFieldOnly(t *testing.T) {
	buf := captureLog(t)
	logItemError(entityValuation, fmt.Errorf("sure API POST /api/v1/valuations: decode response failed: %w",
		&sure.DecodeError{Field: "valuation.amount", Reason: "is not a decimal"}))
	out := buf.String()
	if !strings.Contains(out, "valuation.amount") || !strings.Contains(out, "entity=valuation") {
		t.Fatalf("log = %s, want field and entity", out)
	}
}

func TestLogItemErrorPlainAndNil(t *testing.T) {
	buf := captureLog(t)
	logItemError(entitySplit, errors.New("split rejected"))
	logItemError(entityTag, nil)
	out := buf.String()
	if !strings.Contains(out, `error="split rejected"`) || !strings.Contains(out, "entity=tag") {
		t.Fatalf("log = %s", out)
	}
}
