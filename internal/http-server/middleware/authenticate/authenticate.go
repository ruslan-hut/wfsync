// Package authenticate provides the bearer-token middleware for /v1 routes.
//
// Logging is split by module so a handler error is never mistaken for an
// authorization failure: rejections are logged as "unauthorized" under
// mod=middleware.authenticate, and the outcome of every authorized request
// under mod=http.request.
package authenticate

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"wfsync/entity"
	"wfsync/lib/api/cont"
	"wfsync/lib/api/response"
	"wfsync/lib/sl"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/render"
)

// Authenticate resolves a bearer token to its user.
type Authenticate interface {
	AuthenticateByToken(token string) (*entity.User, error)
}

// New returns a middleware that admits only requests carrying a known bearer
// token and logs the outcome of each admitted request.
func New(log *slog.Logger, auth Authenticate) func(next http.Handler) http.Handler {
	authLog := log.With(sl.Module("middleware.authenticate"))
	reqLog := log.With(sl.Module("http.request"))
	authLog.Info("authenticate middleware initialized")

	return func(next http.Handler) http.Handler {

		fn := func(w http.ResponseWriter, r *http.Request) {
			id := middleware.GetReqID(r.Context())
			remote := r.RemoteAddr
			// if the request is coming from a proxy, use the X-Forwarded-For header
			if xRemote := r.Header.Get("X-Forwarded-For"); xRemote != "" {
				remote = xRemote
			}
			attrs := []any{
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("remote_addr", remote),
				slog.String("request_id", id),
			}

			// A missing header is Debug: in practice it is almost only scanners.
			reject := func(level slog.Level, reason, message string, extra ...any) {
				authLog.With(attrs...).Log(r.Context(), level, "unauthorized",
					append([]any{slog.String("reason", reason), slog.Int("status", http.StatusUnauthorized)}, extra...)...)
				authFailed(w, r, message)
			}

			header := r.Header.Get("Authorization")
			if len(header) == 0 {
				reject(slog.LevelDebug, "authorization header not found", "Authorization header not found")
				return
			}
			token := ""
			if strings.Contains(header, "Bearer") {
				if _, after, ok := strings.Cut(header, " "); ok {
					token = strings.TrimSpace(after)
				}
			}
			if len(token) == 0 {
				reject(slog.LevelWarn, "token not found", "Token not found")
				return
			}
			tokenAttr := sl.Secret("token", token)

			if auth == nil {
				reject(slog.LevelWarn, "authentication not enabled", "Unauthorized: authentication not enabled", tokenAttr)
				return
			}

			user, err := auth.AuthenticateByToken(token)
			if err != nil {
				reject(slog.LevelWarn, "token not found in store", "Unauthorized: token not found", tokenAttr, sl.Err(err))
				return
			}
			// The store answers an unknown token with no user and no error.
			if user == nil {
				reject(slog.LevelWarn, "token not found in store", "Unauthorized: token not found", tokenAttr)
				return
			}
			ctx := cont.PutUser(r.Context(), user)

			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			ww.Header().Set("X-Request-ID", id)
			ww.Header().Set("X-User", user.Username)

			t1 := time.Now()
			defer func() {
				logRequest(r.Context(), reqLog.With(attrs...).With(slog.String("user", user.Username)), ww, time.Since(t1))
			}()
			next.ServeHTTP(ww, r.WithContext(ctx))
		}

		return http.HandlerFunc(fn)
	}
}

// logRequest writes the outcome of an authorized request: 5xx is an error,
// 4xx a rejection by the handler (bad input, wrong payment state), the rest Debug.
func logRequest(ctx context.Context, logger *slog.Logger, ww middleware.WrapResponseWriter, duration time.Duration) {
	status := ww.Status()
	logger = logger.With(
		slog.Int("status", status),
		slog.Int("size", ww.BytesWritten()),
		slog.String("duration", duration.String()),
	)
	switch {
	case status >= http.StatusInternalServerError:
		logger.ErrorContext(ctx, "request failed")
	case status >= http.StatusBadRequest:
		logger.WarnContext(ctx, "request rejected")
	default:
		logger.DebugContext(ctx, "request completed")
	}
}

func authFailed(w http.ResponseWriter, r *http.Request, message string) {
	render.Status(r, http.StatusUnauthorized)
	render.JSON(w, r, response.Error(message))
}
