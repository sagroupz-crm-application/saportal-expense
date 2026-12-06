// Package routes — middleware.go: auth, RBAC, logging, CORS, rate limit.
package routes

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"expense/services"
)

// Health returns a liveness handler for this service.
func Health(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","service":"` + name + `"}`))
	}
}

// ClientIP captures the validated caller IP before authentication or auditing.
func ClientIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(services.WithClientIP(r.Context(), services.RequestClientIP(r))))
	})
}

// Authn validates the Bearer JWT and stores the Principal in the context.
func Authn(m *services.Manager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := r.Header.Get("Authorization")
			if h == "" || !strings.HasPrefix(h, "Bearer ") {
				services.Error(w, r, services.Unauthorized("missing bearer token"))
				return
			}
			claims, err := m.Parse(strings.TrimPrefix(h, "Bearer "))
			if err != nil {
				services.Error(w, r, services.Unauthorized("invalid or expired token"))
				return
			}
			if claims.TokenType != "access" {
				services.Error(w, r, services.Unauthorized("access token required"))
				return
			}
			p, err := services.PrincipalFrom(claims)
			if err != nil {
				services.Error(w, r, services.Unauthorized("malformed token subject"))
				return
			}
			next.ServeHTTP(w, r.WithContext(services.WithPrincipal(r.Context(), p)))
		})
	}
}

// RequireRole allows only the given roles (super_admin always passes).
func RequireRole(roles ...services.Role) func(http.Handler) http.Handler {
	allowed := map[services.Role]bool{}
	for _, r := range roles {
		allowed[r] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := services.FromContext(r.Context())
			if !ok {
				services.Error(w, r, services.Unauthorized("unauthenticated"))
				return
			}
			if p.Role == services.RoleSuperAdmin || allowed[p.Role] {
				next.ServeHTTP(w, r)
				return
			}
			services.Error(w, r, services.Forbidden("insufficient role"))
		})
	}
}

// Chain applies middlewares left-to-right.
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// Logger logs one structured line per request.
func Logger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		slog.Info("http", "method", r.Method, "path", r.URL.Path,
			"status", sw.status, "dur", time.Since(start).String())
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// CORS allows the web admin and mobile clients to call the API.
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PATCH,PUT,DELETE,OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization,Content-Type,X-Request-Id")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RateLimit is a simple per-IP token bucket (requests per second + burst).
func RateLimit(rps float64, burst int) func(http.Handler) http.Handler {
	type bucket struct {
		tokens float64
		last   time.Time
	}
	var mu sync.Mutex
	buckets := map[string]*bucket{}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := strings.Split(r.RemoteAddr, ":")[0]
			mu.Lock()
			b, ok := buckets[ip]
			if !ok {
				b = &bucket{tokens: float64(burst), last: time.Now()}
				buckets[ip] = b
			}
			elapsed := time.Since(b.last).Seconds()
			b.last = time.Now()
			b.tokens += elapsed * rps
			if b.tokens > float64(burst) {
				b.tokens = float64(burst)
			}
			okReq := b.tokens >= 1
			if okReq {
				b.tokens--
			}
			mu.Unlock()
			if !okReq {
				services.Error(w, r, &services.APIError{Status: http.StatusTooManyRequests, Code: "rate_limited", Message: "too many requests"})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
