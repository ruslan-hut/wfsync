package authenticate

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"wfsync/entity"

	"github.com/go-chi/chi/v5/middleware"
)

type fakeAuth map[string]*entity.User

func (f fakeAuth) AuthenticateByToken(token string) (*entity.User, error) {
	if u, ok := f[token]; ok {
		return u, nil
	}
	if token == storeErrToken {
		return nil, errors.New("mongodb find: connection refused")
	}
	return nil, nil
}

const storeErrToken = "store-error-token-123456"

func TestNewLogging(t *testing.T) {
	const goodToken = "good-token-1234567890abcdef"
	auth := fakeAuth{goodToken: {Username: "zoho.support", Token: goodToken}}

	tests := []struct {
		name          string
		header        string
		handlerStatus int
		wantStatus    int
		wantMsg       string
		wantMod       string
		wantLevel     string
		wantReason    string
		wantUser      string
	}{
		{
			name:       "no authorization header",
			wantStatus: http.StatusUnauthorized,
			wantMsg:    "unauthorized",
			wantMod:    "middleware.authenticate",
			wantLevel:  "DEBUG",
			wantReason: "authorization header not found",
		},
		{
			name:       "bearer without token",
			header:     "Bearer",
			wantStatus: http.StatusUnauthorized,
			wantMsg:    "unauthorized",
			wantMod:    "middleware.authenticate",
			wantLevel:  "WARN",
			wantReason: "token not found",
		},
		{
			name:       "bearer with blank token",
			header:     "Bearer   ",
			wantStatus: http.StatusUnauthorized,
			wantMsg:    "unauthorized",
			wantMod:    "middleware.authenticate",
			wantLevel:  "WARN",
			wantReason: "token not found",
		},
		{
			name:       "token store error",
			header:     "Bearer " + storeErrToken,
			wantStatus: http.StatusUnauthorized,
			wantMsg:    "unauthorized",
			wantMod:    "middleware.authenticate",
			wantLevel:  "WARN",
			wantReason: "token not found in store",
		},
		{
			name:       "unknown token",
			header:     "Bearer unknown-token-123456",
			wantStatus: http.StatusUnauthorized,
			wantMsg:    "unauthorized",
			wantMod:    "middleware.authenticate",
			wantLevel:  "WARN",
			wantReason: "token not found in store",
		},
		{
			name:          "handler rejects",
			header:        "Bearer " + goodToken,
			handlerStatus: http.StatusBadRequest,
			wantStatus:    http.StatusBadRequest,
			wantMsg:       "request rejected",
			wantMod:       "http.request",
			wantLevel:     "WARN",
			wantUser:      "zoho.support",
		},
		{
			name:          "handler fails",
			header:        "Bearer " + goodToken,
			handlerStatus: http.StatusInternalServerError,
			wantStatus:    http.StatusInternalServerError,
			wantMsg:       "request failed",
			wantMod:       "http.request",
			wantLevel:     "ERROR",
			wantUser:      "zoho.support",
		},
		{
			name:          "success",
			header:        "Bearer " + goodToken,
			handlerStatus: http.StatusOK,
			wantStatus:    http.StatusOK,
			wantMsg:       "request completed",
			wantMod:       "http.request",
			wantLevel:     "DEBUG",
			wantUser:      "zoho.support",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.handlerStatus)
				_, _ = w.Write([]byte(`{}`))
			})
			h := middleware.RequestID(New(log, auth)(handler))

			req := httptest.NewRequest(http.MethodPost, "/v1/st/capture/123", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}

			var records []map[string]any
			for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
				var m map[string]any
				if err := json.Unmarshal(line, &m); err != nil {
					t.Fatalf("decode log line %q: %v", line, err)
				}
				if m["msg"] == "authenticate middleware initialized" {
					continue
				}
				records = append(records, m)
			}
			if len(records) != 1 {
				t.Fatalf("got %d request records, want 1: %v", len(records), records)
			}
			got := records[0]

			if got["msg"] != tc.wantMsg {
				t.Errorf("msg = %v, want %q", got["msg"], tc.wantMsg)
			}
			if got["mod"] != tc.wantMod {
				t.Errorf("mod = %v, want %q", got["mod"], tc.wantMod)
			}
			if got["level"] != tc.wantLevel {
				t.Errorf("level = %v, want %q", got["level"], tc.wantLevel)
			}
			if got["status"] != float64(tc.wantStatus) {
				t.Errorf("status field = %v, want %d", got["status"], tc.wantStatus)
			}
			if got["path"] != "/v1/st/capture/123" {
				t.Errorf("path = %v", got["path"])
			}
			reqID, _ := got["request_id"].(string)
			if reqID == "" {
				t.Errorf("request_id is empty")
			}
			if tc.wantReason != "" && got["reason"] != tc.wantReason {
				t.Errorf("reason = %v, want %q", got["reason"], tc.wantReason)
			}

			if tc.wantUser == "" {
				if _, ok := got["user"]; ok {
					t.Errorf("unexpected user field: %v", got["user"])
				}
				if tok, ok := got["token"].(string); ok && "Bearer "+tok == tc.header {
					t.Errorf("token logged in clear: %q", tok)
				}
				if rec.Header().Get("X-User") != "" || rec.Header().Get("X-Request-ID") != "" {
					t.Errorf("rejected request got X-User/X-Request-ID headers")
				}
				return
			}
			if got["user"] != tc.wantUser {
				t.Errorf("user = %v, want %q", got["user"], tc.wantUser)
			}
			if _, ok := got["reason"]; ok {
				t.Errorf("unexpected reason on authorized request: %v", got["reason"])
			}
			if _, ok := got["token"]; ok {
				t.Errorf("token must not be logged on authorized request")
			}
			if rec.Header().Get("X-User") != tc.wantUser {
				t.Errorf("X-User = %q, want %q", rec.Header().Get("X-User"), tc.wantUser)
			}
			if rec.Header().Get("X-Request-ID") != reqID {
				t.Errorf("X-Request-ID = %q, want %q", rec.Header().Get("X-Request-ID"), reqID)
			}
		})
	}
}
