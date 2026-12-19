package api

import (
	"net/http"

	"github.com/go-chi/cors"
)

// CORS wraps h so that browsers on origins may call it: the Launchpad
// calls the API straight from the browser. Every response carries
// Access-Control-Allow-Origin, errors and 503s included, and preflight
// OPTIONS requests are answered without reaching h. "*" allows any
// origin; the data is public and no credentials are involved.
func CORS(origins []string) func(http.Handler) http.Handler {
	return cors.Handler(cors.Options{
		AllowedOrigins: origins,
		AllowedMethods: []string{http.MethodGet, http.MethodHead},
		AllowedHeaders: []string{"Accept", "Content-Type"},
		MaxAge:         3600, // seconds browsers may cache a preflight
	})
}
