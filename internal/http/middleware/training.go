package middleware

import (
	"context"
	"net/http"
	"strings"

	"iduna/internal/auth/jwt"
)

// TrainingTokenChecker checks a training token's row: it must exist, be unexpired and not revoked.
// internal/training.Store implements it. Checked on every request, so a revoke takes effect at once.
type TrainingTokenChecker interface {
	CheckTrainingToken(ctx context.Context, claims map[string]any) error
}

// IsTrainingToken reports whether claims belong to an AI training token.
func IsTrainingToken(claims map[string]any) bool {
	return jwt.HasAudience(claims, jwt.TrainingAudience)
}

// RequireTrainingToken accepts only a live training token. It is for the worker side of the training job
// queue (claim / heartbeat / finish); no other token can use those routes.
func RequireTrainingToken(keys *jwt.Keys, tc TrainingTokenChecker) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := liveTrainingClaims(r, keys, tc)
			if !ok {
				writeUnauthorized(w)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), claimsKey, claims)))
		})
	}
}

// RequireAuthOrTrainingToken is RequireAuth that also accepts a live training token. It wraps only the
// checkpoint-push routes; RequirePermission after it still decides, and a training token carries only the
// checkpoint-write permissions of the games it covers. With tc nil it is exactly RequireAuth.
func RequireAuthOrTrainingToken(keys *jwt.Keys, tc TrainingTokenChecker) func(http.Handler) http.Handler {
	plain := RequireAuth(keys)
	return func(next http.Handler) http.Handler {
		fallback := plain(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc != nil {
				if claims, ok := liveTrainingClaims(r, keys, tc); ok {
					next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), claimsKey, claims)))
					return
				}
			}
			fallback.ServeHTTP(w, r)
		})
	}
}

func liveTrainingClaims(r *http.Request, keys *jwt.Keys, tc TrainingTokenChecker) (map[string]any, bool) {
	if tc == nil {
		return nil, false
	}
	ah := r.Header.Get("Authorization")
	if !strings.HasPrefix(ah, "Bearer ") {
		return nil, false
	}
	claims, err := jwt.VerifyTraining(keys, strings.TrimPrefix(ah, "Bearer "))
	if err != nil {
		return nil, false
	}
	if err := tc.CheckTrainingToken(r.Context(), claims); err != nil {
		return nil, false
	}
	return claims, true
}
