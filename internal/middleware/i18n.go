package middleware

import (
	"context"
	"net/http"

	"github.com/haoyiyin/basjoo/internal/i18n"
)

type localeContextKey struct{}

// I18nMiddleware resolves the request locale and stores it in the request
// context for handlers to consume via LocaleFromContext.
func I18nMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			locale := i18n.LocaleFromRequest(r)
			ctx := context.WithValue(r.Context(), localeContextKey{}, locale)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// LocaleFromContext returns the locale stored by I18nMiddleware, defaulting to
// the application default locale when absent.
func LocaleFromContext(ctx context.Context) string {
	if ctx != nil {
		if locale, ok := ctx.Value(localeContextKey{}).(string); ok && locale != "" {
			return locale
		}
	}
	return i18n.DefaultLocale
}
